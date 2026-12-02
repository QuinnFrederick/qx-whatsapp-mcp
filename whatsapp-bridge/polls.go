package main

// Polls (fork addition, see FORK.md).
//
// Creating: POST /api/poll/create builds the poll with whatsmeow's
// BuildPollCreation and sends it like any other message. With dry_run the
// request is validated and the recipient resolved from local data only;
// nothing goes to WhatsApp.
//
// Reading results: a vote is a PollUpdateMessage encrypted with a key derived
// from the poll's message secret. whatsmeow keeps that secret
// (whatsmeow_message_secrets) for polls it sends and for polls it receives, so
// Client.DecryptPollVote can open votes on any poll the bridge has seen. Each
// vote carries the voter's whole current selection (an empty selection takes
// the vote back), so poll_votes keeps one row per voter and the newest vote
// wins. Votes are stored as option hashes (SHA-256 of the option text, which
// is what WhatsApp sends) and matched to option names when the tally is read
// (the MCP server's get_poll_results). A vote that arrives before its poll is
// therefore still counted once the poll is known.

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

const (
	// pollMediaType marks a poll's row in the messages table, so list_messages
	// shows the poll (question as content) with the ID get_poll_results needs.
	pollMediaType  = "poll"
	pollMinOptions = 2
	pollMaxOptions = 12
)

// sendPollMessage is the send seam; tests replace it so nothing reaches WhatsApp.
var sendPollMessage = func(ctx context.Context, client *whatsmeow.Client, to types.JID, msg *waE2E.Message) (whatsmeow.SendResponse, error) {
	return client.SendMessage(ctx, to, msg)
}

func ensurePollSchema(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS polls (
			message_id TEXT NOT NULL,
			chat_jid TEXT NOT NULL,
			sender TEXT,
			question TEXT NOT NULL,
			options TEXT NOT NULL,
			selectable_count INTEGER NOT NULL DEFAULT 0,
			timestamp TIMESTAMP,
			is_from_me BOOLEAN,
			PRIMARY KEY (message_id, chat_jid)
		);
		CREATE TABLE IF NOT EXISTS poll_votes (
			poll_message_id TEXT NOT NULL,
			chat_jid TEXT NOT NULL,
			voter TEXT NOT NULL,
			selected_hashes TEXT NOT NULL,
			vote_timestamp_ms INTEGER NOT NULL,
			vote_message_id TEXT,
			PRIMARY KEY (poll_message_id, chat_jid, voter)
		);
	`)
	if err != nil {
		return fmt.Errorf("failed to create poll tables: %w", err)
	}
	return nil
}

// storedPoll is one poll as kept in the polls table. Options is in the
// order WhatsApp shows them; SelectableCount is 1 for single choice and 0
// for "any number".
type storedPoll struct {
	MessageID       string
	ChatJID         string
	Sender          string
	Question        string
	Options         []string
	SelectableCount uint32
	Timestamp       time.Time
	IsFromMe        bool
}

// StorePoll records a poll and its row in the messages table.
func (store *MessageStore) StorePoll(p storedPoll) error {
	options, err := json.Marshal(p.Options)
	if err != nil {
		return err
	}
	if err := store.StoreMessage(
		p.MessageID, p.ChatJID, p.Sender, p.Question, p.Timestamp, p.IsFromMe,
		pollMediaType, "", "", nil, nil, nil, 0, "",
	); err != nil {
		return err
	}
	_, err = store.db.Exec(
		`INSERT INTO polls (message_id, chat_jid, sender, question, options, selectable_count, timestamp, is_from_me)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(message_id, chat_jid) DO UPDATE SET
			sender = excluded.sender,
			question = excluded.question,
			options = excluded.options,
			selectable_count = excluded.selectable_count,
			timestamp = excluded.timestamp,
			is_from_me = excluded.is_from_me`,
		p.MessageID, p.ChatJID, p.Sender, p.Question, string(options), p.SelectableCount, p.Timestamp, p.IsFromMe,
	)
	return err
}

// StorePollVote keeps the voter's latest selection. A vote older than the one
// already stored (e.g. delivered late, or replayed by history sync) is ignored.
func (store *MessageStore) StorePollVote(pollID, chatJID, voter string, selected [][]byte, timestampMS int64, voteMessageID string) error {
	hashes := make([]string, 0, len(selected))
	for _, h := range selected {
		hashes = append(hashes, hex.EncodeToString(h))
	}
	encoded, err := json.Marshal(hashes)
	if err != nil {
		return err
	}
	_, err = store.db.Exec(
		`INSERT INTO poll_votes (poll_message_id, chat_jid, voter, selected_hashes, vote_timestamp_ms, vote_message_id)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(poll_message_id, chat_jid, voter) DO UPDATE SET
			selected_hashes = excluded.selected_hashes,
			vote_timestamp_ms = excluded.vote_timestamp_ms,
			vote_message_id = excluded.vote_message_id
		WHERE excluded.vote_timestamp_ms >= poll_votes.vote_timestamp_ms`,
		pollID, chatJID, voter, string(encoded), timestampMS, voteMessageID,
	)
	return err
}

// pollCreationOf returns the poll carried by msg, whichever of WhatsApp's poll
// message versions it uses, or nil when msg is not a poll.
func pollCreationOf(msg *waE2E.Message) *waE2E.PollCreationMessage {
	if msg == nil {
		return nil
	}
	for _, p := range []*waE2E.PollCreationMessage{
		msg.GetPollCreationMessage(),
		msg.GetPollCreationMessageV2(),
		msg.GetPollCreationMessageV3(),
		msg.GetPollCreationMessageV5(),
		msg.GetPollCreationMessageV6(),
	} {
		if p != nil {
			return p
		}
	}
	if wrapped := msg.GetPollCreationMessageV4(); wrapped != nil {
		return pollCreationOf(wrapped.GetMessage())
	}
	return nil
}

func pollOptionNames(p *waE2E.PollCreationMessage) []string {
	names := make([]string, 0, len(p.GetOptions()))
	for _, o := range p.GetOptions() {
		names = append(names, o.GetOptionName())
	}
	return names
}

// handlePollMessage stores a poll or a vote on one, and reports whether msg
// was either. chatJID and sender are the resolved forms handleMessage uses
// for every other row, so polls and votes line up with the chat's messages.
func handlePollMessage(client *whatsmeow.Client, store *MessageStore, msg *events.Message, chatJID, sender string, timestamp time.Time, logger waLog.Logger) bool {
	if poll := pollCreationOf(msg.Message); poll != nil {
		p := storedPoll{
			MessageID:       msg.Info.ID,
			ChatJID:         chatJID,
			Sender:          sender,
			Question:        poll.GetName(),
			Options:         pollOptionNames(poll),
			SelectableCount: poll.GetSelectableOptionsCount(),
			Timestamp:       timestamp,
			IsFromMe:        msg.Info.IsFromMe,
		}
		if err := store.StorePoll(p); err != nil {
			logger.Warnf("Failed to store poll %s in %s: %v", msg.Info.ID, chatJID, err)
		} else {
			logger.Infof("Stored poll %s in %s from %s (%d options)", msg.Info.ID, chatJID, sender, len(p.Options))
		}
		return true
	}

	update := msg.Message.GetPollUpdateMessage()
	if update == nil {
		return false
	}
	pollID := update.GetPollCreationMessageKey().GetID()
	if pollID == "" {
		logger.Warnf("Poll vote %s in %s names no poll; ignoring it", msg.Info.ID, chatJID)
		return true
	}
	vote, err := client.DecryptPollVote(context.Background(), msg)
	if err != nil {
		// Usually a poll from before the bridge saw it, so whatsmeow has no
		// secret for it. Nothing to store: the vote can't be read.
		logger.Warnf("Could not decrypt vote %s on poll %s in %s: %v", msg.Info.ID, pollID, chatJID, err)
		return true
	}
	timestampMS := update.GetSenderTimestampMS()
	if timestampMS == 0 {
		timestampMS = msg.Info.Timestamp.UnixMilli()
	}
	if err := store.StorePollVote(pollID, chatJID, sender, vote.GetSelectedOptions(), timestampMS, msg.Info.ID); err != nil {
		logger.Warnf("Failed to store vote %s on poll %s in %s: %v", msg.Info.ID, pollID, chatJID, err)
		return true
	}
	logger.Infof("Stored vote from %s on poll %s in %s (%d option(s) selected)", sender, pollID, chatJID, len(vote.GetSelectedOptions()))
	return true
}

// storeHistoryPoll stores a poll that arrived through history sync, with the
// votes WhatsApp sends alongside it (already decrypted in history sync).
func storeHistoryPoll(client *whatsmeow.Client, store *MessageStore, chatJID string, p storedPoll, updates []*waWeb.PollUpdate, logger waLog.Logger) {
	if err := store.StorePoll(p); err != nil {
		logger.Warnf("Failed to store history poll %s in %s: %v", p.MessageID, chatJID, err)
		return
	}
	chat, _ := types.ParseJID(chatJID)
	for _, u := range updates {
		key := u.GetPollUpdateMessageKey()
		if key == nil || u.GetVote() == nil {
			continue
		}
		voter := historyPollVoter(client, chat, key.GetFromMe(), key.GetParticipant(), key.GetRemoteJID())
		if voter == "" {
			continue
		}
		timestampMS := u.GetSenderTimestampMS()
		if timestampMS == 0 {
			timestampMS = u.GetServerTimestampMS()
		}
		if err := store.StorePollVote(p.MessageID, chatJID, voter, u.GetVote().GetSelectedOptions(), timestampMS, key.GetID()); err != nil {
			logger.Warnf("Failed to store history vote on poll %s in %s: %v", p.MessageID, chatJID, err)
		}
	}
}

// historyPollVoter names the voter of a history-sync vote the way
// messages.sender names people: the phone user part when it is known.
func historyPollVoter(client *whatsmeow.Client, chat types.JID, fromMe bool, participant, remoteJID string) string {
	if fromMe {
		if client.Store != nil && client.Store.ID != nil {
			return client.Store.ID.User
		}
		return ""
	}
	raw := participant
	if raw == "" && chat.Server != types.GroupServer {
		raw = remoteJID
	}
	if raw == "" {
		return ""
	}
	j, err := types.ParseJID(raw)
	if err != nil {
		return ""
	}
	return resolveUserJID(client, j, types.EmptyJID).User
}

// PollCreateRequest is the body of POST /api/poll/create.
type PollCreateRequest struct {
	Recipient      string   `json:"recipient"`
	Question       string   `json:"question"`
	Options        []string `json:"options"`
	MultipleChoice bool     `json:"multiple_choice"`
	DryRun         bool     `json:"dry_run"`
}

// PollCreateResponse describes the poll that was sent, or would be sent on a
// dry run. SendTo is the JID the message is addressed to (a contact's LID
// once WhatsApp has migrated them); ChatJID is where it is stored.
type PollCreateResponse struct {
	Success         bool     `json:"success"`
	Message         string   `json:"message"`
	DryRun          bool     `json:"dry_run"`
	MessageID       string   `json:"message_id,omitempty"`
	ChatJID         string   `json:"chat_jid"`
	SendTo          string   `json:"send_to"`
	Question        string   `json:"question"`
	Options         []string `json:"options"`
	MultipleChoice  bool     `json:"multiple_choice"`
	SelectableCount uint32   `json:"selectable_count"`
	Timestamp       string   `json:"timestamp,omitempty"`
}

// normalizePollRequest trims the request and rejects what WhatsApp would
// reject or miscount, before any connection check, so bad input is a 400.
// Options must differ exactly, because a vote names an option only by the
// hash of its text.
func normalizePollRequest(req *PollCreateRequest) error {
	req.Recipient = strings.TrimSpace(req.Recipient)
	req.Question = strings.TrimSpace(req.Question)
	if req.Recipient == "" {
		return fmt.Errorf("recipient is required")
	}
	if _, err := parsePollRecipient(req.Recipient); err != nil {
		return err
	}
	if req.Question == "" {
		return fmt.Errorf("question is required")
	}
	if len(req.Options) < pollMinOptions || len(req.Options) > pollMaxOptions {
		return fmt.Errorf("a poll needs %d to %d options, got %d", pollMinOptions, pollMaxOptions, len(req.Options))
	}
	seen := make(map[string]bool, len(req.Options))
	for i, o := range req.Options {
		o = strings.TrimSpace(o)
		if o == "" {
			return fmt.Errorf("option %d is empty", i+1)
		}
		if seen[o] {
			return fmt.Errorf("option %q appears more than once", o)
		}
		seen[o] = true
		req.Options[i] = o
	}
	return nil
}

// parsePollRecipient accepts a phone number or a person, LID or group JID.
// Anything else (status@broadcast, newsletters, broadcast lists) is refused:
// a poll there is never what the caller meant.
func parsePollRecipient(recipient string) (types.JID, error) {
	var j types.JID
	if strings.Contains(recipient, "@") {
		parsed, err := types.ParseJID(recipient)
		if err != nil {
			return types.EmptyJID, fmt.Errorf("invalid recipient JID: %v", err)
		}
		j = parsed.ToNonAD()
	} else {
		j = types.JID{User: strings.TrimPrefix(recipient, "+"), Server: types.DefaultUserServer}
	}
	switch j.Server {
	case types.DefaultUserServer, types.HiddenUserServer, types.GroupServer:
	default:
		return types.EmptyJID, fmt.Errorf("polls can only go to a person or a group, not %q", recipient)
	}
	if j.User == "" {
		return types.EmptyJID, fmt.Errorf("invalid recipient %q", recipient)
	}
	if j.Server != types.GroupServer {
		for _, r := range j.User {
			if r < '0' || r > '9' {
				return types.EmptyJID, fmt.Errorf("invalid recipient %q: expected digits", recipient)
			}
		}
	}
	return j, nil
}

// pollSelectableCount maps the caller's choice onto WhatsApp's field: 1 is
// single choice, 0 lets voters pick any number of options.
func pollSelectableCount(multipleChoice bool) int {
	if multipleChoice {
		return 0
	}
	return 1
}

// createPoll builds the poll and, unless req.DryRun, sends and stores it.
// The request must already be normalized. Returns the response and the HTTP
// status to send it with.
func createPoll(ctx context.Context, client *whatsmeow.Client, store *MessageStore, req PollCreateRequest) (PollCreateResponse, int) {
	chat, err := parsePollRecipient(req.Recipient)
	if err != nil {
		return PollCreateResponse{Message: err.Error()}, http.StatusBadRequest
	}
	selectable := pollSelectableCount(req.MultipleChoice)
	resp := PollCreateResponse{
		DryRun:          req.DryRun,
		Question:        req.Question,
		Options:         req.Options,
		MultipleChoice:  req.MultipleChoice,
		SelectableCount: uint32(selectable),
	}

	// Chats are stored under the phone JID (see sendWhatsAppMessage).
	storageChat := resolveUserJID(client, chat, types.EmptyJID)
	resp.ChatJID = storageChat.String()

	msg := client.BuildPollCreation(req.Question, req.Options, selectable)
	settings, err := store.GetChatEphemeralSettings(storageChat.String())
	if err != nil && err != sql.ErrNoRows {
		resp.Message = fmt.Sprintf("Error loading chat settings: %v", err)
		return resp, http.StatusInternalServerError
	}
	if err == nil {
		applyChatEphemeralSettings(msg, settings)
	}

	if req.DryRun {
		// Local lookups only: a dry run must not talk to WhatsApp at all.
		sendTo := chat
		if chat.Server == types.DefaultUserServer && client.Store != nil && client.Store.LIDs != nil {
			if lid, lidErr := client.Store.LIDs.GetLIDForPN(ctx, chat); lidErr == nil && !lid.IsEmpty() {
				sendTo = lid
			}
		}
		resp.SendTo = sendTo.String()
		resp.Success = true
		resp.Message = "Dry run: poll checked, nothing sent"
		return resp, http.StatusOK
	}

	sendTo, err := resolveRecipientJID(client, chat.String())
	if err != nil {
		resp.Message = err.Error()
		return resp, http.StatusBadRequest
	}
	resp.SendTo = sendTo.String()

	sent, err := sendPollMessage(ctx, client, sendTo, msg)
	if err != nil {
		resp.Message = fmt.Sprintf("Error sending poll: %v", err)
		return resp, http.StatusInternalServerError
	}
	timestamp := sent.Timestamp
	if timestamp.IsZero() {
		timestamp = time.Now()
	}
	resp.MessageID = sent.ID
	resp.Timestamp = timestamp.Format(time.RFC3339)
	resp.Success = true
	resp.Message = fmt.Sprintf("Poll sent to %s", req.Recipient)

	// whatsmeow does not echo our own sends back as events, so store the poll
	// here or its votes would have nothing to count against.
	sender := ""
	if client.Store != nil && client.Store.ID != nil {
		sender = client.Store.ID.User
	}
	if err := store.StoreChat(resp.ChatJID, "", timestamp); err != nil {
		fmt.Printf("Warning: failed to store chat for poll %s: %v\n", sent.ID, err)
	}
	if err := store.StorePoll(storedPoll{
		MessageID:       sent.ID,
		ChatJID:         resp.ChatJID,
		Sender:          sender,
		Question:        req.Question,
		Options:         req.Options,
		SelectableCount: uint32(selectable),
		Timestamp:       timestamp,
		IsFromMe:        true,
	}); err != nil {
		fmt.Printf("Warning: poll %s was sent but not stored: %v\n", sent.ID, err)
		resp.Message += " (sent, but not stored locally, so its votes won't be counted)"
	}
	return resp, http.StatusOK
}

func registerPollRoutes(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, client *whatsmeow.Client, store *MessageStore) {
	// POST /api/poll/create
	mux.HandleFunc("/api/poll/create", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			jsonErr(w, http.StatusMethodNotAllowed, "POST only")
			return
		}
		var req PollCreateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			jsonErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		if err := normalizePollRequest(&req); err != nil {
			jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
		fmt.Printf("→ /api/poll/create recipient=%q options=%d multiple_choice=%v dry_run=%v\n",
			req.Recipient, len(req.Options), req.MultipleChoice, req.DryRun)
		if !req.DryRun {
			if !requireClient(w, client) {
				return
			}
			if !client.IsConnected() {
				jsonErr(w, http.StatusServiceUnavailable, "Not connected to WhatsApp")
				return
			}
		}
		resp, status := createPoll(r.Context(), client, store, req)
		fmt.Printf("← /api/poll/create success=%v dry_run=%v message_id=%q status=%q\n", resp.Success, resp.DryRun, resp.MessageID, resp.Message)
		writeJSON(w, status, resp)
	}))
}

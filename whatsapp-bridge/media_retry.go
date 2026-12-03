package main

// Media retry: fetch media whose WhatsApp download link has expired.
//
// WhatsApp's CDN keeps an uploaded file for a few weeks. After that the stored
// direct path answers 403/404/410 and the only copy left is on the phone.
// whatsmeow implements the protocol for asking the phone to upload it again:
//
//   - Client.SendMediaRetryReceipt sends an encrypted "server-error" receipt
//     addressed to our OWN account (the receipt's `to` is the logged-in user's
//     JID). The chat only appears as an attribute inside <rmr> so the phone can
//     find the message. Nothing goes to the chat or its members.
//   - The phone answers with an events.MediaRetry carrying an encrypted
//     notification (DecryptMediaRetryNotification) with a fresh direct path,
//     or NOT_FOUND when it no longer has the file.
//
// This file wires that up three ways: as an automatic fallback inside
// downloadMedia (so /api/download and the MCP download tool get it for free),
// as POST /api/media/retry for one message, and as POST /api/media/retry/batch
// for a list processed one at a time.
//
// messages.media_retry_status / media_retry_at record every request and answer
// so a batch can be resumed without asking again for files already on disk or
// already reported NOT_FOUND. The phone must be online and still hold the file.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// Result statuses returned by the REST endpoints.
const (
	mediaRetryResultDownloaded = "downloaded"
	mediaRetryResultPending    = "pending"
	mediaRetryResultFailed     = "failed"
	mediaRetryResultSkipped    = "skipped"
)

// Values stored in messages.media_retry_status. A failure reported by the phone
// stores whatsmeow's result name (NOT_FOUND, GENERAL_ERROR, DECRYPTION_ERROR).
const (
	mediaRetryStatusRequested  = "requested"
	mediaRetryStatusDownloaded = "downloaded"
	mediaRetryStatusTimeout    = "timeout"
	mediaRetryStatusNotFound   = "NOT_FOUND"
	mediaRetryStatusSendFailed = "SEND_FAILED"
)

const (
	// mediaRetryDeadlineSlack is added to the wait when extending an HTTP
	// write deadline, to cover the download after the phone answers.
	mediaRetryDeadlineSlack = 15 * time.Second
	// mediaRetryAnsweredGrace is how much longer a caller waits once the phone
	// has answered and the file is downloading.
	mediaRetryAnsweredGrace = 30 * time.Second
	// mediaRetryDownloadTimeout bounds the download after a successful answer.
	mediaRetryDownloadTimeout = 2 * time.Minute
	// mediaRetryBatchMaxItems bounds one batch request.
	mediaRetryBatchMaxItems = 200
	// mediaRetryMaxConsecutiveTimeouts stops a batch when the phone has
	// stopped answering (probably offline).
	mediaRetryMaxConsecutiveTimeouts = 5
	// mediaRetryCDNHost rebuilds a stored url from a direct path; downloads
	// only use the path part (see extractDirectPathFromURL).
	mediaRetryCDNHost = "https://mmg.whatsapp.net"
)

// Variables so tests can shorten them.
var (
	mediaRetryWaitTimeout = 60 * time.Second
	mediaRetryBatchGap    = 3 * time.Second
)

var (
	errMediaRetryTimeout     = errors.New("retry requested, phone has not answered; is it online?")
	errMediaRetryDownloading = errors.New("the phone answered but the file is still downloading; try again shortly")
)

// Seams over the whatsmeow calls that need a live connection.
var (
	sendMediaRetryReceipt = func(ctx context.Context, client *whatsmeow.Client, info *types.MessageInfo, mediaKey []byte) error {
		return client.SendMediaRetryReceipt(ctx, info, mediaKey)
	}
	downloadMediaByPath = func(ctx context.Context, client *whatsmeow.Client, directPath string, encFileHash, fileHash, mediaKey []byte, mediaType whatsmeow.MediaType) ([]byte, error) {
		return client.DownloadMediaWithPath(ctx, directPath, encFileHash, fileHash, mediaKey, mediaType, "", false)
	}
)

// isExpiredMediaLinkError reports whether a download failed because the CDN no
// longer serves the file at the stored path.
func isExpiredMediaLinkError(err error) bool {
	return errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410)
}

// mediaRetryOutcome is the result of one answered (or failed) retry.
type mediaRetryOutcome struct {
	Status   string // mediaRetryResultDownloaded or mediaRetryResultFailed
	Code     string // value stored in media_retry_status
	Reason   string
	Path     string
	Filename string
}

// pendingMediaRetry is one request waiting for the phone's answer.
type pendingMediaRetry struct {
	chatJID  string
	answered bool // guarded by mediaRetryTracker.mu
	done     chan struct{}
	once     sync.Once
	outcome  mediaRetryOutcome
}

func (p *pendingMediaRetry) resolve(o mediaRetryOutcome) {
	p.once.Do(func() {
		p.outcome = o
		close(p.done)
	})
}

// mediaRetryTracker holds the in-flight requests, keyed by message ID.
type mediaRetryTracker struct {
	mu      sync.Mutex
	pending map[string]*pendingMediaRetry
}

func newMediaRetryTracker() *mediaRetryTracker {
	return &mediaRetryTracker{pending: make(map[string]*pendingMediaRetry)}
}

var mediaRetries = newMediaRetryTracker()

// register returns the pending entry for a message, creating it when there is
// none. isNew is false when a request is already in flight, in which case the
// caller waits on it instead of asking the phone a second time.
func (t *mediaRetryTracker) register(messageID, chatJID string) (p *pendingMediaRetry, isNew bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if existing, ok := t.pending[messageID]; ok && existing.chatJID == chatJID {
		return existing, false
	}
	p = &pendingMediaRetry{chatJID: chatJID, done: make(chan struct{})}
	t.pending[messageID] = p
	return p, true
}

// take removes and returns the entry for an answer that has arrived, marking
// it answered so a waiter whose timer fires during the download keeps waiting.
func (t *mediaRetryTracker) take(messageID string) *pendingMediaRetry {
	t.mu.Lock()
	defer t.mu.Unlock()
	p, ok := t.pending[messageID]
	if !ok {
		return nil
	}
	delete(t.pending, messageID)
	p.answered = true
	return p
}

// abandon drops a waiter's entry after its timeout. It returns true, and keeps
// nothing, when the phone has already answered.
func (t *mediaRetryTracker) abandon(messageID string, p *pendingMediaRetry) (answered bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if p.answered {
		return true
	}
	if t.pending[messageID] == p {
		delete(t.pending, messageID)
	}
	return false
}

// mediaRetryRow is what a retry needs from the messages table.
type mediaRetryRow struct {
	MessageID     string
	ChatJID       string
	Sender        string
	IsFromMe      bool
	Timestamp     time.Time
	MediaType     string
	MediaKey      []byte
	FileSHA256    []byte
	FileEncSHA256 []byte
	FileLength    uint64
	RetryStatus   string
}

func loadMediaRetryRow(store *MessageStore, messageID, chatJID string) (*mediaRetryRow, error) {
	row := mediaRetryRow{MessageID: messageID, ChatJID: chatJID}
	var sender, mediaType, retryStatus sql.NullString
	var fileLength sql.NullInt64
	err := store.db.QueryRow(
		`SELECT sender, is_from_me, timestamp, media_type, media_key, file_sha256, file_enc_sha256, file_length, media_retry_status
		   FROM messages WHERE id = ? AND chat_jid = ?`,
		messageID, chatJID,
	).Scan(&sender, &row.IsFromMe, &row.Timestamp, &mediaType, &row.MediaKey, &row.FileSHA256, &row.FileEncSHA256, &fileLength, &retryStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("message %s not found in chat %s", messageID, chatJID)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to look up message: %w", err)
	}
	row.Sender = sender.String
	row.MediaType = mediaType.String
	row.RetryStatus = retryStatus.String
	if fileLength.Valid && fileLength.Int64 > 0 {
		row.FileLength = uint64(fileLength.Int64)
	}
	return &row, nil
}

func recordMediaRetryStatus(store *MessageStore, messageID, chatJID, status string) {
	if _, err := store.db.Exec(
		"UPDATE messages SET media_retry_status = ?, media_retry_at = ? WHERE id = ? AND chat_jid = ?",
		status, time.Now(), messageID, chatJID,
	); err != nil {
		fmt.Printf("⚠️ failed to record media retry status %s for %s: %v\n", status, messageID, err)
	}
}

// recordMediaRetryTimeout marks a request as timed out unless an answer has
// already been recorded for it.
func recordMediaRetryTimeout(store *MessageStore, messageID, chatJID string) {
	if _, err := store.db.Exec(
		"UPDATE messages SET media_retry_status = ?, media_retry_at = ? WHERE id = ? AND chat_jid = ? AND media_retry_status = ?",
		mediaRetryStatusTimeout, time.Now(), messageID, chatJID, mediaRetryStatusRequested,
	); err != nil {
		fmt.Printf("⚠️ failed to record media retry timeout for %s: %v\n", messageID, err)
	}
}

// storedSenderJID turns the messages.sender column (usually a bare user part)
// back into a JID.
func storedSenderJID(sender string) types.JID {
	if strings.Contains(sender, "@") {
		if jid, err := types.ParseJID(sender); err == nil {
			return jid.ToNonAD()
		}
	}
	return types.NewJID(sender, types.DefaultUserServer)
}

// buildMediaRetryInfo builds the MessageInfo SendMediaRetryReceipt needs. It
// reads ID, Chat, IsFromMe, IsGroup and, for groups, Sender (sent as the <rmr>
// participant). The receipt itself always goes to our own account.
func buildMediaRetryInfo(messageID string, chat types.JID, storedSender string, isFromMe bool, ownJID types.JID) types.MessageInfo {
	info := types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat:     chat,
			IsFromMe: isFromMe,
			IsGroup:  chat.Server == types.GroupServer,
		},
		ID: messageID,
	}
	switch {
	case isFromMe:
		info.Sender = ownJID.ToNonAD()
	case info.IsGroup:
		if storedSender != "" {
			info.Sender = storedSenderJID(storedSender)
		}
	default:
		// In a direct chat the other person is the sender.
		info.Sender = chat
	}
	return info
}

// requestMediaRetry asks the phone to re-upload a message's media and returns
// the pending entry to wait on. If a request for the message is already in
// flight it returns that one without asking again.
func requestMediaRetry(ctx context.Context, client *whatsmeow.Client, store *MessageStore, messageID, chatJID string) (*pendingMediaRetry, error) {
	if client == nil || client.Store == nil || client.Store.ID == nil {
		return nil, errors.New("not logged in to WhatsApp")
	}
	row, err := loadMediaRetryRow(store, messageID, chatJID)
	if err != nil {
		return nil, err
	}
	if row.MediaType == "" {
		return nil, errors.New("not a media message")
	}
	if len(row.MediaKey) == 0 || len(row.FileSHA256) == 0 || len(row.FileEncSHA256) == 0 {
		return nil, errors.New("incomplete media information: no media key or file hashes stored for this message")
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return nil, fmt.Errorf("invalid chat_jid: %w", err)
	}
	info := buildMediaRetryInfo(messageID, chat, row.Sender, row.IsFromMe, *client.Store.ID)
	if info.IsGroup && info.Sender.IsEmpty() {
		return nil, errors.New("group message has no stored sender; cannot address the retry")
	}

	p, isNew := mediaRetries.register(messageID, chatJID)
	if !isNew {
		return p, nil
	}
	// Record before sending so a fast answer's status is never overwritten.
	recordMediaRetryStatus(store, messageID, chatJID, mediaRetryStatusRequested)
	if err := sendMediaRetryReceipt(ctx, client, &info, row.MediaKey); err != nil {
		mediaRetries.abandon(messageID, p)
		recordMediaRetryStatus(store, messageID, chatJID, mediaRetryStatusSendFailed)
		return nil, fmt.Errorf("failed to send media retry request: %w", err)
	}
	fmt.Printf("📨 Media retry requested for %s in %s\n", messageID, chatJID)
	return p, nil
}

// waitMediaRetry waits up to timeout for the phone's answer. A timeout returns
// errMediaRetryTimeout; an answer that arrives later is still processed by
// handleMediaRetryEvent and recorded.
func waitMediaRetry(ctx context.Context, store *MessageStore, messageID string, p *pendingMediaRetry, timeout time.Duration) (mediaRetryOutcome, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-p.done:
		return p.outcome, nil
	case <-ctx.Done():
		mediaRetries.abandon(messageID, p)
		return mediaRetryOutcome{}, ctx.Err()
	case <-timer.C:
	}

	if !mediaRetries.abandon(messageID, p) {
		recordMediaRetryTimeout(store, messageID, p.chatJID)
		return mediaRetryOutcome{}, errMediaRetryTimeout
	}
	// The phone answered and the file is downloading: give it a little longer.
	grace := time.NewTimer(mediaRetryAnsweredGrace)
	defer grace.Stop()
	select {
	case <-p.done:
		return p.outcome, nil
	case <-ctx.Done():
		return mediaRetryOutcome{}, ctx.Err()
	case <-grace.C:
		return mediaRetryOutcome{}, errMediaRetryDownloading
	}
}

// requestAndAwaitMediaRetry is requestMediaRetry followed by waitMediaRetry.
func requestAndAwaitMediaRetry(ctx context.Context, client *whatsmeow.Client, store *MessageStore, messageID, chatJID string, timeout time.Duration) (mediaRetryOutcome, error) {
	p, err := requestMediaRetry(ctx, client, store, messageID, chatJID)
	if err != nil {
		return mediaRetryOutcome{}, err
	}
	return waitMediaRetry(ctx, store, messageID, p, timeout)
}

// handleMediaRetryEvent receives the phone's answer. It runs on whatsmeow's
// event goroutine, so the decrypt-and-download work is moved off it.
func handleMediaRetryEvent(client *whatsmeow.Client, store *MessageStore, evt *events.MediaRetry, logger waLog.Logger) {
	p := mediaRetries.take(evt.MessageID)
	var chatJID string
	if p != nil {
		chatJID = p.chatJID
	} else {
		// No caller is waiting (it timed out, or the bridge restarted). Only act
		// on retries this bridge asked for.
		chatJID = evt.ChatID.ToNonAD().String()
		row, err := loadMediaRetryRow(store, evt.MessageID, chatJID)
		if err != nil || (row.RetryStatus != mediaRetryStatusRequested && row.RetryStatus != mediaRetryStatusTimeout) {
			logger.Infof("Ignoring media retry answer for %s in %s: not requested by this bridge", evt.MessageID, chatJID)
			return
		}
	}
	go func() {
		outcome := processMediaRetryAnswer(client, store, evt, chatJID)
		if outcome.Status == mediaRetryResultDownloaded {
			logger.Infof("✅ Media retry for %s downloaded to %s", evt.MessageID, outcome.Path)
		} else {
			logger.Warnf("❌ Media retry for %s failed: %s", evt.MessageID, outcome.Reason)
		}
		if p != nil {
			p.resolve(outcome)
		}
	}()
}

// processMediaRetryAnswer decrypts the phone's answer, downloads the file from
// the new path, saves it where downloadMedia would and records the result.
func processMediaRetryAnswer(client *whatsmeow.Client, store *MessageStore, evt *events.MediaRetry, chatJID string) mediaRetryOutcome {
	row, err := loadMediaRetryRow(store, evt.MessageID, chatJID)
	if err != nil {
		return mediaRetryOutcome{Status: mediaRetryResultFailed, Reason: err.Error()}
	}
	fail := func(code, reason string) mediaRetryOutcome {
		recordMediaRetryStatus(store, row.MessageID, row.ChatJID, code)
		return mediaRetryOutcome{Status: mediaRetryResultFailed, Code: code, Reason: reason}
	}

	if evt.Error != nil {
		// whatsmeow documents code 2 as "media no longer available on phone".
		if evt.Error.Code == 2 {
			return fail(mediaRetryStatusNotFound, "NOT_FOUND: the phone no longer has this file")
		}
		code := fmt.Sprintf("ERROR_%d", evt.Error.Code)
		return fail(code, fmt.Sprintf("%s: the phone answered with error code %d", code, evt.Error.Code))
	}

	notif, err := whatsmeow.DecryptMediaRetryNotification(evt, row.MediaKey)
	if err != nil {
		return fail("DECRYPT_FAILED", fmt.Sprintf("could not decrypt the phone's answer: %v", err))
	}
	if result := notif.GetResult(); result != waMmsRetry.MediaRetryNotification_SUCCESS {
		name := result.String()
		reason := name
		if result == waMmsRetry.MediaRetryNotification_NOT_FOUND {
			reason = "NOT_FOUND: the phone no longer has this file"
		}
		return fail(name, reason)
	}
	directPath := notif.GetDirectPath()
	if directPath == "" {
		return fail("NO_PATH", "the phone reported success but sent no download path")
	}

	// Save the new path so later downloads of this message use it.
	if _, err := store.db.Exec(
		"UPDATE messages SET url = ? WHERE id = ? AND chat_jid = ?",
		mediaRetryCDNHost+directPath, row.MessageID, row.ChatJID,
	); err != nil {
		fmt.Printf("⚠️ failed to save new media path for %s: %v\n", row.MessageID, err)
	}

	mediaType, err := whatsmeowMediaType(row.MediaType)
	if err != nil {
		return fail("DOWNLOAD_FAILED", err.Error())
	}
	ctx, cancel := context.WithTimeout(context.Background(), mediaRetryDownloadTimeout)
	defer cancel()
	data, err := downloadMediaByPath(ctx, client, directPath, row.FileEncSHA256, row.FileSHA256, row.MediaKey, mediaType)
	if err != nil {
		return fail("DOWNLOAD_FAILED", fmt.Sprintf("the phone re-uploaded the file but the download failed: %v", err))
	}
	if row.FileLength > 0 && uint64(len(data)) != row.FileLength {
		// whatsmeow has already checked the SHA-256, so this is informational.
		fmt.Printf("⚠️ media retry for %s: got %d bytes, stored length is %d\n", row.MessageID, len(data), row.FileLength)
	}

	filename, localPath := mediaFileLocation(row.ChatJID, row.MediaType, row.Timestamp, row.MessageID)
	absPath, err := writeMediaFile(localPath, data)
	if err != nil {
		return fail("SAVE_FAILED", err.Error())
	}
	recordMediaRetryStatus(store, row.MessageID, row.ChatJID, mediaRetryStatusDownloaded)
	return mediaRetryOutcome{
		Status:   mediaRetryResultDownloaded,
		Code:     mediaRetryStatusDownloaded,
		Path:     absPath,
		Filename: filename,
	}
}

// writeMediaFile writes through a temporary file so an interrupted write never
// leaves a truncated file that downloadMedia would treat as complete.
func writeMediaFile(localPath string, data []byte) (string, error) {
	if err := os.MkdirAll(filepath.Dir(localPath), 0755); err != nil {
		return "", fmt.Errorf("failed to create chat directory: %w", err)
	}
	tmp := localPath + ".part"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return "", fmt.Errorf("failed to save media file: %w", err)
	}
	if err := os.Rename(tmp, localPath); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("failed to save media file: %w", err)
	}
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return "", fmt.Errorf("failed to get absolute path: %w", err)
	}
	return absPath, nil
}

// --- REST endpoints ---

// MediaRetryRequest is one message to retry.
type MediaRetryRequest struct {
	MessageID string `json:"message_id"`
	ChatJID   string `json:"chat_jid"`
}

// MediaRetryResult is the outcome for one message.
type MediaRetryResult struct {
	MessageID string `json:"message_id"`
	ChatJID   string `json:"chat_jid"`
	Status    string `json:"status"`           // downloaded | pending | failed | skipped
	Code      string `json:"code,omitempty"`   // media_retry_status value, e.g. NOT_FOUND or timeout
	Reason    string `json:"reason,omitempty"` // human-readable detail
	Path      string `json:"path,omitempty"`   // absolute file path when downloaded

	asked bool // a retry receipt was sent for this item
}

// MediaRetryResponse is the body of POST /api/media/retry.
type MediaRetryResponse struct {
	Success bool `json:"success"`
	MediaRetryResult
}

// MediaRetryBatchRequest is the body of POST /api/media/retry/batch.
type MediaRetryBatchRequest struct {
	Items []MediaRetryRequest `json:"items"`
}

// MediaRetryBatchResponse is the result of a batch.
type MediaRetryBatchResponse struct {
	Success      bool               `json:"success"`
	Message      string             `json:"message"`
	StoppedEarly bool               `json:"stopped_early"`
	Counts       map[string]int     `json:"counts"`
	Results      []MediaRetryResult `json:"results"`
}

func validateMediaRetryRequest(req MediaRetryRequest) error {
	if strings.TrimSpace(req.MessageID) == "" || strings.TrimSpace(req.ChatJID) == "" {
		return errors.New("message_id and chat_jid are required")
	}
	jid, err := types.ParseJID(req.ChatJID)
	if err != nil || jid.User == "" || jid.Server == "" {
		return fmt.Errorf("invalid chat_jid %q", req.ChatJID)
	}
	return nil
}

// retryOneMedia runs one retry and maps it to a REST result. When skipNotFound
// is set (batches), a message the phone already reported NOT_FOUND is not
// asked about again.
func retryOneMedia(ctx context.Context, client *whatsmeow.Client, store *MessageStore, req MediaRetryRequest, skipNotFound bool) MediaRetryResult {
	res := MediaRetryResult{MessageID: req.MessageID, ChatJID: req.ChatJID}
	row, err := loadMediaRetryRow(store, req.MessageID, req.ChatJID)
	if err != nil {
		res.Status, res.Reason = mediaRetryResultFailed, err.Error()
		return res
	}
	if row.MediaType == "" {
		res.Status, res.Reason = mediaRetryResultFailed, "not a media message"
		return res
	}
	_, localPath := mediaFileLocation(row.ChatJID, row.MediaType, row.Timestamp, row.MessageID)
	if _, err := os.Stat(localPath); err == nil {
		abs, _ := filepath.Abs(localPath)
		res.Status, res.Code, res.Path, res.Reason = mediaRetryResultDownloaded, mediaRetryStatusDownloaded, abs, "already on disk"
		return res
	}
	if skipNotFound && row.RetryStatus == mediaRetryStatusNotFound {
		res.Status, res.Code = mediaRetryResultFailed, mediaRetryStatusNotFound
		res.Reason = "NOT_FOUND recorded earlier: the phone no longer has this file; not asked again"
		return res
	}

	res.asked = true
	outcome, err := requestAndAwaitMediaRetry(ctx, client, store, req.MessageID, req.ChatJID, mediaRetryWaitTimeout)
	switch {
	case errors.Is(err, errMediaRetryTimeout):
		res.Status, res.Code, res.Reason = mediaRetryResultPending, mediaRetryStatusTimeout, err.Error()
	case errors.Is(err, errMediaRetryDownloading):
		res.Status, res.Code, res.Reason = mediaRetryResultPending, mediaRetryStatusRequested, err.Error()
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		res.Status, res.Code, res.Reason = mediaRetryResultPending, mediaRetryStatusRequested, "the caller went away before the phone answered"
	case err != nil:
		res.Status, res.Reason = mediaRetryResultFailed, err.Error()
	default:
		res.Status, res.Code, res.Reason, res.Path = outcome.Status, outcome.Code, outcome.Reason, outcome.Path
	}
	return res
}

// runMediaRetryBatch processes items one at a time, waiting gap after each one
// that asked the phone, and stops after maxConsecutiveTimeouts timeouts in a
// row. Items not reached are reported as skipped.
func runMediaRetryBatch(ctx context.Context, items []MediaRetryRequest, gap time.Duration, maxConsecutiveTimeouts int, one func(context.Context, MediaRetryRequest) MediaRetryResult) (results []MediaRetryResult, stopReason string) {
	results = make([]MediaRetryResult, 0, len(items))
	consecutiveTimeouts := 0
	for i, item := range items {
		if stopReason == "" && consecutiveTimeouts >= maxConsecutiveTimeouts {
			stopReason = fmt.Sprintf("stopped after %d consecutive timeouts; the phone is probably offline", consecutiveTimeouts)
		}
		if stopReason == "" && ctx.Err() != nil {
			stopReason = "the caller went away; batch stopped"
		}
		if stopReason != "" {
			results = append(results, MediaRetryResult{
				MessageID: item.MessageID, ChatJID: item.ChatJID,
				Status: mediaRetryResultSkipped, Reason: stopReason,
			})
			continue
		}

		res := one(ctx, item)
		results = append(results, res)
		if !res.asked {
			continue
		}
		if res.Status == mediaRetryResultPending && res.Code == mediaRetryStatusTimeout {
			consecutiveTimeouts++
		} else {
			consecutiveTimeouts = 0
		}
		if i < len(items)-1 && gap > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(gap):
			}
		}
	}
	return results, stopReason
}

// extendWriteDeadline lets one handler outlive the server's WriteTimeout. A
// zero duration removes the deadline.
func extendWriteDeadline(w http.ResponseWriter, d time.Duration) {
	var deadline time.Time
	if d > 0 {
		deadline = time.Now().Add(d)
	}
	// ErrNotSupported (e.g. httptest recorders) leaves the server default.
	_ = http.NewResponseController(w).SetWriteDeadline(deadline)
}

// mediaRetryBatchMu allows one batch at a time so the phone is never asked for
// two uploads at once.
var mediaRetryBatchMu sync.Mutex

// registerMediaRetryRoutes wires POST /api/media/retry and
// POST /api/media/retry/batch onto an existing mux.
func registerMediaRetryRoutes(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, client *whatsmeow.Client, store *MessageStore) {
	ready := func(w http.ResponseWriter) bool {
		if !client.IsConnected() {
			http.Error(w, "Not connected to WhatsApp", http.StatusServiceUnavailable)
			return false
		}
		if client.Store == nil || client.Store.ID == nil {
			http.Error(w, "Client is not paired", http.StatusServiceUnavailable)
			return false
		}
		return true
	}

	mux.HandleFunc("/api/media/retry", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req MediaRetryRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if err := validateMediaRetryRequest(req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if !ready(w) {
			return
		}
		fmt.Printf("→ /api/media/retry message_id=%s chat_jid=%s\n", req.MessageID, req.ChatJID)
		extendWriteDeadline(w, mediaRetryWaitTimeout+mediaRetryAnsweredGrace+mediaRetryDeadlineSlack)

		res := retryOneMedia(r.Context(), client, store, req, false)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(MediaRetryResponse{
			Success:          res.Status == mediaRetryResultDownloaded,
			MediaRetryResult: res,
		})
	}))

	mux.HandleFunc("/api/media/retry/batch", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req MediaRetryBatchRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if len(req.Items) == 0 {
			http.Error(w, "items is required", http.StatusBadRequest)
			return
		}
		if len(req.Items) > mediaRetryBatchMaxItems {
			http.Error(w, fmt.Sprintf("at most %d items per batch", mediaRetryBatchMaxItems), http.StatusBadRequest)
			return
		}
		for i, item := range req.Items {
			if err := validateMediaRetryRequest(item); err != nil {
				http.Error(w, fmt.Sprintf("items[%d]: %v", i, err), http.StatusBadRequest)
				return
			}
		}
		if !ready(w) {
			return
		}
		if !mediaRetryBatchMu.TryLock() {
			http.Error(w, "A media retry batch is already running", http.StatusConflict)
			return
		}
		defer mediaRetryBatchMu.Unlock()

		fmt.Printf("→ /api/media/retry/batch items=%d\n", len(req.Items))
		// A batch can run for many minutes; the caller sets its own timeout.
		extendWriteDeadline(w, 0)

		results, stopReason := runMediaRetryBatch(r.Context(), req.Items, mediaRetryBatchGap, mediaRetryMaxConsecutiveTimeouts,
			func(ctx context.Context, item MediaRetryRequest) MediaRetryResult {
				return retryOneMedia(ctx, client, store, item, true)
			})
		counts := map[string]int{}
		for _, res := range results {
			counts[res.Status]++
		}
		msg := fmt.Sprintf("%d downloaded, %d failed, %d pending, %d skipped",
			counts[mediaRetryResultDownloaded], counts[mediaRetryResultFailed], counts[mediaRetryResultPending], counts[mediaRetryResultSkipped])
		if stopReason != "" {
			msg += "; " + stopReason
		}
		fmt.Printf("← /api/media/retry/batch %s\n", msg)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(MediaRetryBatchResponse{
			Success:      true,
			Message:      msg,
			StoppedEarly: stopReason != "",
			Counts:       counts,
			Results:      results,
		})
	}))
}

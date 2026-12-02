package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"go.mau.fi/whatsmeow/util/gcmutil"
	"go.mau.fi/whatsmeow/util/hkdfutil"
	"google.golang.org/protobuf/proto"
)

var (
	pollSelf    = types.JID{User: "447700900001", Server: types.DefaultUserServer}
	pollPeer    = types.JID{User: "447700900002", Server: types.DefaultUserServer}
	pollPeerLID = types.JID{User: "90000000000002", Server: types.HiddenUserServer}
	pollMember  = types.JID{User: "447700900003", Server: types.DefaultUserServer}
	pollGroup   = types.JID{User: "120363000000000009", Server: types.GroupServer}
)

// memMsgSecrets is an in-memory whatsmeow message-secret store, so the real
// Client.DecryptPollVote runs in tests.
type memMsgSecrets struct{ m map[string][]byte }

func secretKey(chat, sender types.JID, id types.MessageID) string {
	return chat.ToNonAD().String() + "|" + sender.ToNonAD().String() + "|" + id
}

func (s *memMsgSecrets) PutMessageSecrets(_ context.Context, inserts []store.MessageSecretInsert) error {
	for _, in := range inserts {
		s.m[secretKey(in.Chat, in.Sender, in.ID)] = in.Secret
	}
	return nil
}

func (s *memMsgSecrets) PutMessageSecret(_ context.Context, chat, sender types.JID, id types.MessageID, secret []byte) error {
	s.m[secretKey(chat, sender, id)] = secret
	return nil
}

func (s *memMsgSecrets) GetMessageSecret(_ context.Context, chat, sender types.JID, id types.MessageID) ([]byte, types.JID, error) {
	return s.m[secretKey(chat, sender, id)], sender, nil
}

type pollFixture struct {
	client  *whatsmeow.Client
	store   *MessageStore
	secrets *memMsgSecrets
	sent    []sentPoll
	sendErr error
}

type sentPoll struct {
	to  types.JID
	msg *waE2E.Message
}

func newPollFixture(t *testing.T) *pollFixture {
	t.Helper()
	f := &pollFixture{secrets: &memMsgSecrets{m: map[string][]byte{}}}
	lids := &mockLIDStore{
		lidByPN: map[types.JID]types.JID{pollPeer: pollPeerLID},
		pnByLID: map[types.JID]types.JID{pollPeerLID: pollPeer},
	}
	f.client = newTestClientWithSelf(lids, pollSelf)
	f.client.Store.MsgSecrets = f.secrets
	f.store = newTestMessageStore(t)
	// :memory: is one database per connection; keep a single connection.
	f.store.db.SetMaxOpenConns(1)
	if err := ensurePollSchema(f.store.db); err != nil {
		t.Fatal(err)
	}
	// A named group chat, so handleMessage never asks the (fake) server for
	// group info.
	if err := f.store.StoreChat(pollGroup.String(), "Test group", time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}

	prev := sendPollMessage
	sendPollMessage = func(_ context.Context, _ *whatsmeow.Client, to types.JID, msg *waE2E.Message) (whatsmeow.SendResponse, error) {
		f.sent = append(f.sent, sentPoll{to: to, msg: msg})
		if f.sendErr != nil {
			return whatsmeow.SendResponse{}, f.sendErr
		}
		return whatsmeow.SendResponse{ID: "3EB0POLL00000001", Timestamp: time.Unix(1796220000, 0)}, nil
	}
	t.Cleanup(func() { sendPollMessage = prev })
	return f
}

func (f *pollFixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.store.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func (f *pollFixture) voteHashes(t *testing.T, pollID string, chat types.JID, voter string) []string {
	t.Helper()
	var raw string
	err := f.store.db.QueryRow(
		`SELECT selected_hashes FROM poll_votes WHERE poll_message_id = ? AND chat_jid = ? AND voter = ?`,
		pollID, chat.String(), voter,
	).Scan(&raw)
	if err != nil {
		t.Fatalf("read vote of %s: %v", voter, err)
	}
	var hashes []string
	if err := json.Unmarshal([]byte(raw), &hashes); err != nil {
		t.Fatal(err)
	}
	return hashes
}

func optionHash(name string) string {
	h := sha256.Sum256([]byte(name))
	return hex.EncodeToString(h[:])
}

// encryptVote encrypts a vote the way a phone does (whatsmeow's
// generateMsgSecretKey for "Poll Vote"), so the bridge's real decryption runs.
func encryptVote(t *testing.T, secret []byte, pollID string, pollSender, voter types.JID, selected ...string) *waE2E.PollEncValue {
	t.Helper()
	hashes := make([][]byte, 0, len(selected))
	for _, s := range selected {
		h := sha256.Sum256([]byte(s))
		hashes = append(hashes, h[:])
	}
	plaintext, err := proto.Marshal(&waE2E.PollVoteMessage{SelectedOptions: hashes})
	if err != nil {
		t.Fatal(err)
	}
	orig := pollSender.ToNonAD().String()
	mod := voter.ToNonAD().String()
	key := hkdfutil.SHA256(secret, nil, []byte(pollID+orig+mod+"Poll Vote"), 32)
	iv := []byte("0123456789ab")
	ciphertext, err := gcmutil.Encrypt(key, iv, plaintext, []byte(pollID+"\x00"+mod))
	if err != nil {
		t.Fatal(err)
	}
	return &waE2E.PollEncValue{EncPayload: ciphertext, EncIV: iv}
}

// voteEvent is a vote as whatsmeow hands it to the event handler. pollKey is
// the poll's key from the voter's side.
func voteEvent(id string, chat, voter types.JID, pollKey *waCommon.MessageKey, vote *waE2E.PollEncValue, senderMS int64) *events.Message {
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: voter, IsGroup: chat.Server == types.GroupServer},
			ID:            id,
			Timestamp:     time.UnixMilli(senderMS),
		},
		Message: &waE2E.Message{PollUpdateMessage: &waE2E.PollUpdateMessage{
			PollCreationMessageKey: pollKey,
			Vote:                   vote,
			SenderTimestampMS:      proto.Int64(senderMS),
		}},
	}
}

func TestNormalizePollRequest(t *testing.T) {
	ok := PollCreateRequest{Recipient: " 447700900002 ", Question: "  Which day? ", Options: []string{" Tue ", "Wed"}}
	if err := normalizePollRequest(&ok); err != nil {
		t.Fatalf("valid request rejected: %v", err)
	}
	if ok.Recipient != "447700900002" || ok.Question != "Which day?" || ok.Options[0] != "Tue" {
		t.Fatalf("not trimmed: %+v", ok)
	}

	twelve := make([]string, 12)
	for i := range twelve {
		twelve[i] = strings.Repeat("x", i+1)
	}
	if err := normalizePollRequest(&PollCreateRequest{Recipient: "447700900002", Question: "Q", Options: twelve}); err != nil {
		t.Fatalf("12 options rejected: %v", err)
	}

	cases := map[string]PollCreateRequest{
		"no recipient":      {Question: "Q", Options: []string{"a", "b"}},
		"bad recipient":     {Recipient: "status@broadcast", Question: "Q", Options: []string{"a", "b"}},
		"no question":       {Recipient: "447700900002", Question: "  ", Options: []string{"a", "b"}},
		"one option":        {Recipient: "447700900002", Question: "Q", Options: []string{"a"}},
		"thirteen options":  {Recipient: "447700900002", Question: "Q", Options: append(append([]string{}, twelve...), "13")},
		"empty option":      {Recipient: "447700900002", Question: "Q", Options: []string{"a", " "}},
		"duplicate options": {Recipient: "447700900002", Question: "Q", Options: []string{"a", " a"}},
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			if err := normalizePollRequest(&req); err == nil {
				t.Fatalf("accepted %+v", req)
			}
		})
	}
}

func TestParsePollRecipient(t *testing.T) {
	good := map[string]types.JID{
		"447700900002":                  pollPeer,
		"+447700900002":                 pollPeer,
		"447700900002@s.whatsapp.net":   pollPeer,
		"447700900002:7@s.whatsapp.net": pollPeer,
		"90000000000002@lid":            pollPeerLID,
		"120363000000000009@g.us":       pollGroup,
	}
	for in, want := range good {
		got, err := parsePollRecipient(in)
		if err != nil || got != want {
			t.Errorf("parsePollRecipient(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"status@broadcast", "120363000000000009@newsletter", "1234@broadcast", "abc", "4477abc@s.whatsapp.net", "@s.whatsapp.net"} {
		if got, err := parsePollRecipient(bad); err == nil {
			t.Errorf("parsePollRecipient(%q) = %v, want error", bad, got)
		}
	}
}

func TestPollEndpoint_ValidationAuthAndDryRun(t *testing.T) {
	const token = "supersecrettoken1234567890abcdef"
	f := newPollFixture(t)
	// Not logged in (no Store.ID): a real send stops at the client check, so
	// nothing in this test can be sent.
	loggedOut := newTestClient(&mockLIDStore{lidByPN: map[types.JID]types.JID{pollPeer: pollPeerLID}})
	handler := newRESTMux(loggedOut, f.store, 8080, token, nil)

	valid := `{"recipient":"447700900002","question":"Which day?","options":["Tue","Wed","Thu"]}`
	cases := []struct {
		name, method, body string
		auth               bool
		want               int
	}{
		{"no token", http.MethodPost, valid, false, http.StatusUnauthorized},
		{"wrong method", http.MethodGet, "", true, http.StatusMethodNotAllowed},
		{"bad json", http.MethodPost, "{", true, http.StatusBadRequest},
		{"too few options", http.MethodPost, `{"recipient":"447700900002","question":"Q","options":["a"]}`, true, http.StatusBadRequest},
		{"status broadcast", http.MethodPost, `{"recipient":"status@broadcast","question":"Q","options":["a","b"]}`, true, http.StatusBadRequest},
		{"not logged in", http.MethodPost, valid, true, http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "http://127.0.0.1:8080/api/poll/create", strings.NewReader(tc.body))
			if tc.auth {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.want, rec.Body.String())
			}
		})
	}

	t.Run("dry run", func(t *testing.T) {
		body := `{"recipient":"447700900002","question":"Which day?","options":["Tue","Wed","Thu"],"multiple_choice":true,"dry_run":true}`
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/poll/create", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d (body: %s)", rec.Code, rec.Body.String())
		}
		var resp PollCreateResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if !resp.Success || !resp.DryRun || resp.MessageID != "" {
			t.Fatalf("unexpected dry-run response: %+v", resp)
		}
		if resp.ChatJID != pollPeer.String() || resp.SendTo != pollPeerLID.String() {
			t.Fatalf("chat_jid=%s send_to=%s, want %s and the cached LID %s", resp.ChatJID, resp.SendTo, pollPeer, pollPeerLID)
		}
		if !resp.MultipleChoice || resp.SelectableCount != 0 {
			t.Fatalf("multiple choice should map to selectable_count 0: %+v", resp)
		}
	})

	if len(f.sent) != 0 {
		t.Fatalf("endpoint tests sent %d poll(s); none may be sent", len(f.sent))
	}
	if n := f.count(t, `SELECT COUNT(*) FROM polls`); n != 0 {
		t.Fatalf("dry run stored %d poll(s)", n)
	}
}

func TestCreatePoll_SendsBuiltPollAndStoresIt(t *testing.T) {
	f := newPollFixture(t)
	req := PollCreateRequest{Recipient: "447700900002", Question: "Which day?", Options: []string{"Tue", "Wed", "Thu"}}
	if err := normalizePollRequest(&req); err != nil {
		t.Fatal(err)
	}

	resp, status := createPoll(context.Background(), f.client, f.store, req)
	if status != http.StatusOK || !resp.Success {
		t.Fatalf("createPoll = %d %+v", status, resp)
	}
	if len(f.sent) != 1 {
		t.Fatalf("sent %d messages, want 1", len(f.sent))
	}
	got := f.sent[0]
	if got.to != pollPeerLID {
		t.Errorf("sent to %s, want the contact's LID %s", got.to, pollPeerLID)
	}
	poll := got.msg.GetPollCreationMessage()
	if poll.GetName() != "Which day?" || strings.Join(pollOptionNames(poll), ",") != "Tue,Wed,Thu" {
		t.Errorf("poll = %q %v", poll.GetName(), pollOptionNames(poll))
	}
	if poll.GetSelectableOptionsCount() != 1 {
		t.Errorf("single choice should send selectable count 1, got %d", poll.GetSelectableOptionsCount())
	}
	if len(got.msg.GetMessageContextInfo().GetMessageSecret()) != 32 {
		t.Error("poll must carry a 32-byte message secret, or votes can't be decrypted")
	}

	if resp.MessageID != "3EB0POLL00000001" || resp.ChatJID != pollPeer.String() {
		t.Errorf("response = %+v", resp)
	}
	var question, options, sender string
	var selectable int
	var fromMe bool
	err := f.store.db.QueryRow(
		`SELECT question, options, selectable_count, sender, is_from_me FROM polls WHERE message_id = ? AND chat_jid = ?`,
		resp.MessageID, pollPeer.String(),
	).Scan(&question, &options, &selectable, &sender, &fromMe)
	if err != nil {
		t.Fatalf("poll not stored: %v", err)
	}
	if question != "Which day?" || options != `["Tue","Wed","Thu"]` || selectable != 1 || sender != pollSelf.User || !fromMe {
		t.Errorf("stored poll = %q %s %d %s %v", question, options, selectable, sender, fromMe)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM messages WHERE id = ? AND chat_jid = ? AND media_type = 'poll' AND content = 'Which day?'`,
		resp.MessageID, pollPeer.String()); n != 1 {
		t.Errorf("poll should appear in messages once, found %d", n)
	}
}

func TestCreatePoll_DisappearingChatCarriesTimer(t *testing.T) {
	f := newPollFixture(t)
	if err := f.store.StoreChat(pollGroup.String(), "Group", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpdateChatEphemeralSettings(pollGroup.String(), 604800, 1796000000); err != nil {
		t.Fatal(err)
	}
	req := PollCreateRequest{Recipient: pollGroup.String(), Question: "Q", Options: []string{"a", "b"}, MultipleChoice: true}
	if err := normalizePollRequest(&req); err != nil {
		t.Fatal(err)
	}
	if _, status := createPoll(context.Background(), f.client, f.store, req); status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	poll := f.sent[0].msg.GetPollCreationMessage()
	if poll.GetContextInfo().GetExpiration() != 604800 {
		t.Errorf("poll in a disappearing chat must carry the timer, got %d", poll.GetContextInfo().GetExpiration())
	}
	if poll.GetSelectableOptionsCount() != 0 {
		t.Errorf("multiple choice should send selectable count 0, got %d", poll.GetSelectableOptionsCount())
	}
	if f.sent[0].to != pollGroup {
		t.Errorf("group poll sent to %s", f.sent[0].to)
	}
}

func TestCreatePoll_SendFailureStoresNothing(t *testing.T) {
	f := newPollFixture(t)
	f.sendErr = errors.New("server said no")
	req := PollCreateRequest{Recipient: pollGroup.String(), Question: "Q", Options: []string{"a", "b"}}
	if err := normalizePollRequest(&req); err != nil {
		t.Fatal(err)
	}
	resp, status := createPoll(context.Background(), f.client, f.store, req)
	if status != http.StatusInternalServerError || resp.Success || !strings.Contains(resp.Message, "server said no") {
		t.Fatalf("createPoll = %d %+v", status, resp)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM polls`); n != 0 {
		t.Fatalf("failed send stored %d poll(s)", n)
	}
}

func TestHandleMessage_StoresIncomingPoll(t *testing.T) {
	f := newPollFixture(t)
	msg := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: pollGroup, Sender: pollMember, IsGroup: true},
			ID:            "3AINCOMINGPOLL0001",
			Timestamp:     time.Unix(1796220000, 0),
		},
		// Phones send newer polls as V3; any version must be recognised.
		Message: &waE2E.Message{PollCreationMessageV3: &waE2E.PollCreationMessage{
			Name:                   proto.String("Bring what?"),
			Options:                []*waE2E.PollCreationMessage_Option{{OptionName: proto.String("Food")}, {OptionName: proto.String("Drink")}},
			SelectableOptionsCount: proto.Uint32(0),
		}},
	}
	handleMessage(f.client, f.store, msg, testLogger())

	var question, options, sender string
	err := f.store.db.QueryRow(`SELECT question, options, sender FROM polls WHERE message_id = ? AND chat_jid = ?`,
		msg.Info.ID, pollGroup.String()).Scan(&question, &options, &sender)
	if err != nil {
		t.Fatalf("incoming poll not stored: %v", err)
	}
	if question != "Bring what?" || options != `["Food","Drink"]` || sender != pollMember.User {
		t.Errorf("stored %q %s %s", question, options, sender)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM messages WHERE id = ? AND media_type = 'poll'`, msg.Info.ID); n != 1 {
		t.Errorf("incoming poll should be listed in messages, found %d", n)
	}
}

func TestHandleMessage_DecryptsVotesAndKeepsTheNewest(t *testing.T) {
	f := newPollFixture(t)
	const pollID = "3EB0POLL00000002"
	secret := []byte("0123456789abcdef0123456789abcdef")
	// Quinn's poll in a DM with the peer: the secret is stored under the
	// poll's sender (Quinn), and the peer's votes name Quinn as the poll's
	// remote JID.
	if err := f.secrets.PutMessageSecret(context.Background(), pollPeer, pollSelf, pollID, secret); err != nil {
		t.Fatal(err)
	}
	key := &waCommon.MessageKey{RemoteJID: proto.String(pollSelf.String()), FromMe: proto.Bool(false), ID: proto.String(pollID)}
	vote := func(id string, ms int64, options ...string) {
		ev := voteEvent(id, pollPeer, pollPeer, key, encryptVote(t, secret, pollID, pollSelf, pollPeer, options...), ms)
		handleMessage(f.client, f.store, ev, testLogger())
	}

	vote("V1", 1000, "Tue")
	if got := f.voteHashes(t, pollID, pollPeer, pollPeer.User); len(got) != 1 || got[0] != optionHash("Tue") {
		t.Fatalf("first vote = %v", got)
	}

	vote("V2", 3000, "Wed", "Thu")
	vote("V-late", 2000, "Tue") // older than V2: must not win
	got := f.voteHashes(t, pollID, pollPeer, pollPeer.User)
	if len(got) != 2 || got[0] != optionHash("Wed") || got[1] != optionHash("Thu") {
		t.Fatalf("after a changed vote and a late old one = %v, want Wed+Thu", got)
	}

	vote("V3", 4000) // empty selection: vote withdrawn
	if got := f.voteHashes(t, pollID, pollPeer, pollPeer.User); len(got) != 0 {
		t.Fatalf("withdrawn vote = %v, want empty", got)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM poll_votes`); n != 1 {
		t.Fatalf("one voter should have one row, found %d", n)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM messages WHERE id LIKE 'V%'`); n != 0 {
		t.Fatalf("votes must not be stored as messages, found %d", n)
	}
}

func TestHandleMessage_GroupVoteDecrypts(t *testing.T) {
	f := newPollFixture(t)
	const pollID = "3EB0POLL00000003"
	secret := []byte("fedcba9876543210fedcba9876543210")
	if err := f.secrets.PutMessageSecret(context.Background(), pollGroup, pollSelf, pollID, secret); err != nil {
		t.Fatal(err)
	}
	key := &waCommon.MessageKey{
		RemoteJID:   proto.String(pollGroup.String()),
		Participant: proto.String(pollSelf.String()),
		FromMe:      proto.Bool(false),
		ID:          proto.String(pollID),
	}
	ev := voteEvent("GV1", pollGroup, pollMember, key, encryptVote(t, secret, pollID, pollSelf, pollMember, "Drink"), 5000)
	handleMessage(f.client, f.store, ev, testLogger())

	if got := f.voteHashes(t, pollID, pollGroup, pollMember.User); len(got) != 1 || got[0] != optionHash("Drink") {
		t.Fatalf("group vote = %v", got)
	}
}

func TestHandleMessage_UndecryptableVoteIsSkipped(t *testing.T) {
	f := newPollFixture(t)
	key := &waCommon.MessageKey{RemoteJID: proto.String(pollSelf.String()), ID: proto.String("3EB0UNKNOWNPOLL")}
	vote := encryptVote(t, []byte("0123456789abcdef0123456789abcdef"), "3EB0UNKNOWNPOLL", pollSelf, pollPeer, "Tue")
	handleMessage(f.client, f.store, voteEvent("V9", pollPeer, pollPeer, key, vote, 1000), testLogger())

	if n := f.count(t, `SELECT COUNT(*) FROM poll_votes`); n != 0 {
		t.Fatalf("a vote without a known secret can't be read and must not be stored; found %d", n)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM messages WHERE id = 'V9'`); n != 0 {
		t.Fatal("vote leaked into messages")
	}
}

func TestStoreHistoryPoll_StoresPollAndItsVotes(t *testing.T) {
	f := newPollFixture(t)
	hash := func(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }
	p := storedPoll{
		MessageID: "3AHISTORYPOLL0001", ChatJID: pollGroup.String(), Sender: pollMember.User,
		Question: "When?", Options: []string{"Sat", "Sun"}, SelectableCount: 1, Timestamp: time.Unix(1796000000, 0),
	}
	updates := []*waWeb.PollUpdate{
		{ // Quinn's own vote
			PollUpdateMessageKey: &waCommon.MessageKey{RemoteJID: proto.String(pollGroup.String()), FromMe: proto.Bool(true), ID: proto.String("HV1")},
			Vote:                 &waE2E.PollVoteMessage{SelectedOptions: [][]byte{hash("Sat")}},
			SenderTimestampMS:    proto.Int64(1000),
		},
		{ // a member voting under their LID, resolved to the phone number
			PollUpdateMessageKey: &waCommon.MessageKey{RemoteJID: proto.String(pollGroup.String()), Participant: proto.String(pollPeerLID.String()), ID: proto.String("HV2")},
			Vote:                 &waE2E.PollVoteMessage{SelectedOptions: [][]byte{hash("Sun")}},
			ServerTimestampMS:    proto.Int64(2000),
		},
	}
	storeHistoryPoll(f.client, f.store, pollGroup.String(), p, updates, testLogger())

	if n := f.count(t, `SELECT COUNT(*) FROM polls WHERE message_id = ?`, p.MessageID); n != 1 {
		t.Fatalf("history poll stored %d times", n)
	}
	if got := f.voteHashes(t, p.MessageID, pollGroup, pollSelf.User); len(got) != 1 || got[0] != optionHash("Sat") {
		t.Errorf("own history vote = %v", got)
	}
	if got := f.voteHashes(t, p.MessageID, pollGroup, pollPeer.User); len(got) != 1 || got[0] != optionHash("Sun") {
		t.Errorf("member history vote = %v", got)
	}
}

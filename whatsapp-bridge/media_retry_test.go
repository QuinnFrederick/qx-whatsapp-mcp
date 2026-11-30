package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"go.mau.fi/whatsmeow/util/gcmutil"
	"go.mau.fi/whatsmeow/util/hkdfutil"
	"google.golang.org/protobuf/proto"
)

var (
	retrySelf  = types.JID{User: "447700900001", Server: types.DefaultUserServer}
	retryPeer  = types.JID{User: "447700900002", Server: types.DefaultUserServer}
	retryGroup = types.JID{User: "120363000000000001", Server: types.GroupServer}
)

const (
	retryMsgID   = "3AFEEDFACE0000000001"
	retryNewPath = "/v/t62.7117-24/new_path.enc?ccb=11-4&oh=abc&oe=def"
)

// retryFixture is an isolated store, working directory and set of seams for
// one media-retry test.
type retryFixture struct {
	t        *testing.T
	client   *whatsmeow.Client
	store    *MessageStore
	mediaKey []byte
	content  []byte

	mu           sync.Mutex
	receipts     []types.MessageInfo
	downloadPath string
	// onReceipt runs inside the fake SendMediaRetryReceipt, standing in for
	// the phone. Nil means the phone never answers.
	onReceipt func(info types.MessageInfo)
}

func newRetryFixture(t *testing.T) *retryFixture {
	t.Helper()
	t.Chdir(t.TempDir())

	f := &retryFixture{
		t:        t,
		client:   newTestClientWithSelf(&mockLIDStore{}, retrySelf),
		store:    newTestMessageStore(t),
		mediaKey: bytes.Repeat([]byte{7}, 32),
		content:  []byte("OggS fake voice note"),
	}
	// The answer is processed on its own goroutine; with ":memory:" a second
	// pooled connection would open a different, empty database.
	f.store.db.SetMaxOpenConns(1)
	if err := ensureMessageStoreSchema(f.store.db); err != nil {
		t.Fatalf("ensureMessageStoreSchema: %v", err)
	}

	origTracker, origWait, origGap := mediaRetries, mediaRetryWaitTimeout, mediaRetryBatchGap
	origSend, origByPath, origDirect := sendMediaRetryReceipt, downloadMediaByPath, downloadMediaDirect
	t.Cleanup(func() {
		mediaRetries, mediaRetryWaitTimeout, mediaRetryBatchGap = origTracker, origWait, origGap
		sendMediaRetryReceipt, downloadMediaByPath, downloadMediaDirect = origSend, origByPath, origDirect
	})
	mediaRetries = newMediaRetryTracker()
	mediaRetryWaitTimeout = 2 * time.Second

	sendMediaRetryReceipt = func(_ context.Context, _ *whatsmeow.Client, info *types.MessageInfo, _ []byte) error {
		f.mu.Lock()
		f.receipts = append(f.receipts, *info)
		answer := f.onReceipt
		f.mu.Unlock()
		if answer != nil {
			answer(*info)
		}
		return nil
	}
	downloadMediaByPath = func(_ context.Context, _ *whatsmeow.Client, directPath string, _, fileHash, _ []byte, _ whatsmeow.MediaType) ([]byte, error) {
		f.mu.Lock()
		f.downloadPath = directPath
		f.mu.Unlock()
		if sum := sha256.Sum256(f.content); !bytes.Equal(sum[:], fileHash) {
			return nil, errors.New("hash mismatch")
		}
		return f.content, nil
	}
	// The stored link has expired.
	downloadMediaDirect = func(context.Context, *whatsmeow.Client, *MediaDownloader) ([]byte, error) {
		return nil, whatsmeow.ErrMediaDownloadFailedWith403
	}
	return f
}

// insertAudio stores a voice note with full media info.
func (f *retryFixture) insertAudio(id string, chat types.JID, sender string, fromMe bool) {
	f.t.Helper()
	sum := sha256.Sum256(f.content)
	if _, err := f.store.db.Exec(`INSERT OR IGNORE INTO chats (jid, name) VALUES (?, ?)`, chat.String(), "chat"); err != nil {
		f.t.Fatalf("insert chat: %v", err)
	}
	_, err := f.store.db.Exec(
		`INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length)
		 VALUES (?, ?, ?, '', ?, ?, 'audio', 'x.ogg', ?, ?, ?, ?, ?)`,
		id, chat.String(), sender, time.Date(2026, 9, 8, 9, 14, 54, 0, time.UTC), fromMe,
		"https://mmg.whatsapp.net/v/t62.7117-24/old_path.enc?ccb=11-4&oh=old&oe=old",
		f.mediaKey, sum[:], bytes.Repeat([]byte{9}, 32), len(f.content),
	)
	if err != nil {
		f.t.Fatalf("insert message: %v", err)
	}
}

func (f *retryFixture) retryStatus(id string, chat types.JID) (status string, at bool) {
	f.t.Helper()
	var s *string
	var ts any
	if err := f.store.db.QueryRow(`SELECT media_retry_status, media_retry_at FROM messages WHERE id = ? AND chat_jid = ?`, id, chat.String()).Scan(&s, &ts); err != nil {
		f.t.Fatalf("query retry status: %v", err)
	}
	if s == nil {
		return "", ts != nil
	}
	return *s, ts != nil
}

func (f *retryFixture) receiptCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.receipts)
}

// phoneAnswer builds the encrypted answer the phone would send, the same way
// whatsmeow's DecryptMediaRetryNotification expects it.
func phoneAnswer(t *testing.T, msgID string, chat types.JID, mediaKey []byte, result waMmsRetry.MediaRetryNotification_ResultType, directPath string) *events.MediaRetry {
	t.Helper()
	notif := &waMmsRetry.MediaRetryNotification{StanzaID: proto.String(msgID), Result: result.Enum()}
	if directPath != "" {
		notif.DirectPath = proto.String(directPath)
	}
	plaintext, err := proto.Marshal(notif)
	if err != nil {
		t.Fatalf("marshal notification: %v", err)
	}
	iv := bytes.Repeat([]byte{1}, 12)
	key := hkdfutil.SHA256(mediaKey, nil, []byte("WhatsApp Media Retry Notification"), 32)
	ciphertext, err := gcmutil.Encrypt(key, iv, plaintext, []byte(msgID))
	if err != nil {
		t.Fatalf("encrypt notification: %v", err)
	}
	return &events.MediaRetry{Ciphertext: ciphertext, IV: iv, MessageID: msgID, ChatID: chat, FromMe: true, Timestamp: time.Now()}
}

func TestBuildMediaRetryInfo(t *testing.T) {
	ownDevice := types.JID{User: retrySelf.User, Device: 12, Server: types.DefaultUserServer}

	t.Run("from me in a direct chat", func(t *testing.T) {
		info := buildMediaRetryInfo("ID1", retryPeer, retrySelf.User, true, ownDevice)
		if info.ID != "ID1" || info.Chat != retryPeer || !info.IsFromMe || info.IsGroup {
			t.Fatalf("unexpected info: %+v", info)
		}
		if info.Sender != retrySelf {
			t.Fatalf("Sender = %v, want own non-device JID %v", info.Sender, retrySelf)
		}
	})

	t.Run("incoming direct message", func(t *testing.T) {
		info := buildMediaRetryInfo("ID2", retryPeer, retryPeer.User, false, ownDevice)
		if info.IsFromMe || info.IsGroup || info.Sender != retryPeer || info.Chat != retryPeer {
			t.Fatalf("unexpected info: %+v", info)
		}
	})

	t.Run("incoming group message uses the stored sender as participant", func(t *testing.T) {
		info := buildMediaRetryInfo("ID3", retryGroup, retryPeer.User, false, ownDevice)
		if !info.IsGroup || info.IsFromMe || info.Chat != retryGroup {
			t.Fatalf("unexpected info: %+v", info)
		}
		if info.Sender != retryPeer {
			t.Fatalf("Sender = %v, want %v", info.Sender, retryPeer)
		}
	})

	t.Run("group sender stored as a full JID", func(t *testing.T) {
		lid := types.JID{User: "185366493536339", Server: types.HiddenUserServer}
		info := buildMediaRetryInfo("ID4", retryGroup, lid.String(), false, ownDevice)
		if info.Sender != lid {
			t.Fatalf("Sender = %v, want %v", info.Sender, lid)
		}
	})

	t.Run("own message in a group", func(t *testing.T) {
		info := buildMediaRetryInfo("ID5", retryGroup, retrySelf.User, true, ownDevice)
		if !info.IsGroup || !info.IsFromMe || info.Sender != retrySelf {
			t.Fatalf("unexpected info: %+v", info)
		}
	})
}

func TestIsExpiredMediaLinkError(t *testing.T) {
	for _, err := range []error{whatsmeow.ErrMediaDownloadFailedWith403, whatsmeow.ErrMediaDownloadFailedWith404, whatsmeow.ErrMediaDownloadFailedWith410} {
		if !isExpiredMediaLinkError(err) {
			t.Errorf("%v should count as an expired link", err)
		}
	}
	other := whatsmeow.DownloadHTTPError{Response: &http.Response{StatusCode: 500}}
	for _, err := range []error{other, errors.New("boom"), whatsmeow.ErrInvalidMediaSHA256} {
		if isExpiredMediaLinkError(err) {
			t.Errorf("%v should not count as an expired link", err)
		}
	}
}

// A 403 makes downloadMedia ask the phone, and a SUCCESS answer is downloaded
// from the new path, saved where downloadMedia saves files and recorded.
func TestDownloadMedia_403FallsBackToRetryAndDownloadsNewPath(t *testing.T) {
	f := newRetryFixture(t)
	f.insertAudio(retryMsgID, retryPeer, retrySelf.User, true)
	f.onReceipt = func(info types.MessageInfo) {
		handleMediaRetryEvent(f.client, f.store, phoneAnswer(t, info.ID, info.Chat, f.mediaKey, waMmsRetry.MediaRetryNotification_SUCCESS, retryNewPath), testLogger())
	}

	ok, mediaType, filename, path, err := downloadMedia(f.client, f.store, retryMsgID, retryPeer.String())
	if err != nil || !ok {
		t.Fatalf("downloadMedia = %v, %v; want success", ok, err)
	}
	if mediaType != "audio" {
		t.Errorf("mediaType = %q, want audio", mediaType)
	}
	wantName, wantLocal := mediaFileLocation(retryPeer.String(), "audio", time.Date(2026, 9, 8, 9, 14, 54, 0, time.UTC), retryMsgID)
	if filename != wantName {
		t.Errorf("filename = %q, want %q", filename, wantName)
	}
	if !strings.HasSuffix(path, wantLocal[len("store"):]) {
		t.Errorf("path = %q, want it to end in %q", path, wantLocal)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, f.content) {
		t.Fatalf("saved file = %q, %v; want the downloaded content", got, err)
	}

	if f.receiptCount() != 1 {
		t.Fatalf("receipts sent = %d, want 1", f.receiptCount())
	}
	info := f.receipts[0]
	if info.ID != retryMsgID || info.Chat != retryPeer || !info.IsFromMe || info.IsGroup || info.Sender != retrySelf {
		t.Errorf("receipt info = %+v", info)
	}
	if f.downloadPath != retryNewPath {
		t.Errorf("downloaded from %q, want the new path %q", f.downloadPath, retryNewPath)
	}
	var url string
	_ = f.store.db.QueryRow(`SELECT url FROM messages WHERE id = ?`, retryMsgID).Scan(&url)
	if url != mediaRetryCDNHost+retryNewPath || extractDirectPathFromURL(url) != retryNewPath {
		t.Errorf("stored url = %q, want the new path saved", url)
	}
	if status, at := f.retryStatus(retryMsgID, retryPeer); status != mediaRetryStatusDownloaded || !at {
		t.Errorf("media_retry_status = %q (at set: %v), want downloaded", status, at)
	}

	// A second call finds the file on disk and asks nothing.
	if ok, _, _, _, err := downloadMedia(f.client, f.store, retryMsgID, retryPeer.String()); !ok || err != nil {
		t.Fatalf("second downloadMedia = %v, %v", ok, err)
	}
	if f.receiptCount() != 1 {
		t.Errorf("receipts sent = %d after a cached download, want 1", f.receiptCount())
	}
}

func TestDownloadMedia_OnlyExpiredLinksTriggerRetry(t *testing.T) {
	f := newRetryFixture(t)
	f.insertAudio(retryMsgID, retryPeer, retrySelf.User, true)
	downloadMediaDirect = func(context.Context, *whatsmeow.Client, *MediaDownloader) ([]byte, error) {
		return nil, whatsmeow.DownloadHTTPError{Response: &http.Response{StatusCode: 500}}
	}
	if ok, _, _, _, err := downloadMedia(f.client, f.store, retryMsgID, retryPeer.String()); ok || err == nil {
		t.Fatalf("downloadMedia on a 500 = %v, %v; want failure", ok, err)
	}
	if f.receiptCount() != 0 {
		t.Errorf("a 500 sent %d retry receipts, want 0", f.receiptCount())
	}
}

// Automatic downloads of incoming media never send a retry receipt.
func TestDownloadMediaNoRetry_DoesNotAskThePhone(t *testing.T) {
	f := newRetryFixture(t)
	f.insertAudio(retryMsgID, retryPeer, retrySelf.User, true)
	ok, _, _, _, err := downloadMediaForMessage(f.client, f.store, retryMsgID, retryPeer.String())
	if ok || err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("downloadMediaForMessage = %v, %v; want the 403 error", ok, err)
	}
	if f.receiptCount() != 0 {
		t.Errorf("auto-download sent %d retry receipts, want 0", f.receiptCount())
	}
}

func TestMediaRetry_NotFoundIsRecordedAndSurfaced(t *testing.T) {
	cases := []struct {
		name   string
		answer func(t *testing.T, f *retryFixture, info types.MessageInfo) *events.MediaRetry
	}{
		{"encrypted NOT_FOUND result", func(t *testing.T, f *retryFixture, info types.MessageInfo) *events.MediaRetry {
			return phoneAnswer(t, info.ID, info.Chat, f.mediaKey, waMmsRetry.MediaRetryNotification_NOT_FOUND, "")
		}},
		{"plain error code 2", func(_ *testing.T, _ *retryFixture, info types.MessageInfo) *events.MediaRetry {
			return &events.MediaRetry{MessageID: info.ID, ChatID: info.Chat, Error: &events.MediaRetryError{Code: 2}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRetryFixture(t)
			f.insertAudio(retryMsgID, retryPeer, retrySelf.User, true)
			f.onReceipt = func(info types.MessageInfo) {
				handleMediaRetryEvent(f.client, f.store, tc.answer(t, f, info), testLogger())
			}
			ok, _, _, _, err := downloadMedia(f.client, f.store, retryMsgID, retryPeer.String())
			if ok || err == nil || !strings.Contains(err.Error(), "NOT_FOUND") {
				t.Fatalf("downloadMedia = %v, %v; want a NOT_FOUND error", ok, err)
			}
			if status, at := f.retryStatus(retryMsgID, retryPeer); status != mediaRetryStatusNotFound || !at {
				t.Errorf("media_retry_status = %q (at set: %v), want NOT_FOUND", status, at)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.downloadPath != "" {
				t.Errorf("downloaded from %q after NOT_FOUND", f.downloadPath)
			}
		})
	}
}

func TestMediaRetry_TimeoutIsRecordedAndLateAnswerStillLands(t *testing.T) {
	f := newRetryFixture(t)
	f.insertAudio(retryMsgID, retryPeer, retrySelf.User, true)
	mediaRetryWaitTimeout = 50 * time.Millisecond // the phone never answers in time

	ok, _, _, _, err := downloadMedia(f.client, f.store, retryMsgID, retryPeer.String())
	if ok || err == nil || err.Error() != "retry requested, phone has not answered; is it online?" {
		t.Fatalf("downloadMedia = %v, %v; want the timeout error", ok, err)
	}
	if status, at := f.retryStatus(retryMsgID, retryPeer); status != mediaRetryStatusTimeout || !at {
		t.Fatalf("media_retry_status = %q (at set: %v), want timeout", status, at)
	}

	// The answer turns up after the caller gave up: it is still saved.
	handleMediaRetryEvent(f.client, f.store, phoneAnswer(t, retryMsgID, retryPeer, f.mediaKey, waMmsRetry.MediaRetryNotification_SUCCESS, retryNewPath), testLogger())
	deadline := time.Now().Add(2 * time.Second)
	for {
		if status, _ := f.retryStatus(retryMsgID, retryPeer); status == mediaRetryStatusDownloaded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("late answer was not downloaded")
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, local := mediaFileLocation(retryPeer.String(), "audio", time.Date(2026, 9, 8, 9, 14, 54, 0, time.UTC), retryMsgID)
	if _, err := os.Stat(local); err != nil {
		t.Errorf("late answer file missing: %v", err)
	}
}

// An answer for a message this bridge never asked about is ignored.
func TestHandleMediaRetryEvent_IgnoresUnrequestedAnswers(t *testing.T) {
	f := newRetryFixture(t)
	f.insertAudio(retryMsgID, retryPeer, retrySelf.User, true)
	handleMediaRetryEvent(f.client, f.store, phoneAnswer(t, retryMsgID, retryPeer, f.mediaKey, waMmsRetry.MediaRetryNotification_SUCCESS, retryNewPath), testLogger())
	time.Sleep(50 * time.Millisecond)
	if status, _ := f.retryStatus(retryMsgID, retryPeer); status != "" {
		t.Errorf("media_retry_status = %q, want untouched", status)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.downloadPath != "" {
		t.Errorf("downloaded %q for an unrequested answer", f.downloadPath)
	}
}

func TestRetryOneMedia_BatchSkipsFilesOnDiskAndRecordedNotFound(t *testing.T) {
	f := newRetryFixture(t)
	other := "3AFEEDFACE0000000002"
	f.insertAudio(retryMsgID, retryPeer, retrySelf.User, true)
	f.insertAudio(other, retryPeer, retrySelf.User, true)

	_, local := mediaFileLocation(retryPeer.String(), "audio", time.Date(2026, 9, 8, 9, 14, 54, 0, time.UTC), retryMsgID)
	if _, err := writeMediaFile(local, f.content); err != nil {
		t.Fatal(err)
	}
	recordMediaRetryStatus(f.store, other, retryPeer.String(), mediaRetryStatusNotFound)

	onDisk := retryOneMedia(context.Background(), f.client, f.store, MediaRetryRequest{retryMsgID, retryPeer.String()}, true)
	if onDisk.Status != mediaRetryResultDownloaded || onDisk.Path == "" || onDisk.asked {
		t.Errorf("file on disk: %+v", onDisk)
	}
	notFound := retryOneMedia(context.Background(), f.client, f.store, MediaRetryRequest{other, retryPeer.String()}, true)
	if notFound.Status != mediaRetryResultFailed || notFound.Code != mediaRetryStatusNotFound || notFound.asked {
		t.Errorf("recorded NOT_FOUND: %+v", notFound)
	}
	if f.receiptCount() != 0 {
		t.Errorf("resumed batch sent %d receipts, want 0", f.receiptCount())
	}
}

func TestRunMediaRetryBatch_StopsAfterConsecutiveTimeouts(t *testing.T) {
	items := make([]MediaRetryRequest, 10)
	for i := range items {
		items[i] = MediaRetryRequest{MessageID: string(rune('A' + i)), ChatJID: retryPeer.String()}
	}
	var calls []string
	one := func(_ context.Context, item MediaRetryRequest) MediaRetryResult {
		calls = append(calls, item.MessageID)
		res := MediaRetryResult{MessageID: item.MessageID, asked: true, Status: mediaRetryResultPending, Code: mediaRetryStatusTimeout}
		if item.MessageID == "B" { // a success resets the count
			res.Status, res.Code = mediaRetryResultDownloaded, mediaRetryStatusDownloaded
		}
		return res
	}

	results, stop := runMediaRetryBatch(context.Background(), items, 0, 5, one)
	// A times out, B succeeds, then C..G are five timeouts in a row.
	if got := strings.Join(calls, ""); got != "ABCDEFG" {
		t.Fatalf("processed %q, want ABCDEFG", got)
	}
	if stop == "" || !strings.Contains(stop, "5 consecutive timeouts") {
		t.Errorf("stop reason = %q", stop)
	}
	if len(results) != len(items) {
		t.Fatalf("results = %d, want one per item", len(results))
	}
	for _, res := range results[7:] {
		if res.Status != mediaRetryResultSkipped {
			t.Errorf("item %s status = %q, want skipped", res.MessageID, res.Status)
		}
	}
}

func TestRunMediaRetryBatch_GapOnlyAfterItemsThatAsked(t *testing.T) {
	items := []MediaRetryRequest{{"A", "c"}, {"B", "c"}, {"C", "c"}}
	one := func(_ context.Context, item MediaRetryRequest) MediaRetryResult {
		// Only B asks the phone.
		return MediaRetryResult{MessageID: item.MessageID, Status: mediaRetryResultDownloaded, asked: item.MessageID == "B"}
	}
	start := time.Now()
	_, stop := runMediaRetryBatch(context.Background(), items, 100*time.Millisecond, 5, one)
	elapsed := time.Since(start)
	if stop != "" {
		t.Errorf("stop reason = %q", stop)
	}
	if elapsed < 100*time.Millisecond || elapsed > 190*time.Millisecond {
		t.Errorf("batch took %v, want one 100ms gap", elapsed)
	}
}

func TestMediaRetryEndpoints_ValidationAndAuth(t *testing.T) {
	const token = "supersecrettoken1234567890abcdef"
	// Not connected: valid requests stop at the connection check, so nothing
	// is ever sent from this test.
	handler := newRESTMux(newTestClient(&mockLIDStore{}), newTestMessageStore(t), 8080, token, nil)

	valid := `{"message_id":"3AFEEDFACE0000000001","chat_jid":"447700900002@s.whatsapp.net"}`
	validBatch := `{"items":[` + valid + `]}`
	tooMany := `{"items":[` + strings.TrimSuffix(strings.Repeat(valid+",", mediaRetryBatchMaxItems+1), ",") + `]}`

	cases := []struct {
		name, path, method, body string
		auth                     bool
		want                     int
	}{
		{"single: no token", "/api/media/retry", http.MethodPost, valid, false, http.StatusUnauthorized},
		{"single: wrong method", "/api/media/retry", http.MethodGet, "", true, http.StatusMethodNotAllowed},
		{"single: bad json", "/api/media/retry", http.MethodPost, "{", true, http.StatusBadRequest},
		{"single: missing chat_jid", "/api/media/retry", http.MethodPost, `{"message_id":"X"}`, true, http.StatusBadRequest},
		{"single: missing message_id", "/api/media/retry", http.MethodPost, `{"chat_jid":"447700900002@s.whatsapp.net"}`, true, http.StatusBadRequest},
		{"single: bad chat_jid", "/api/media/retry", http.MethodPost, `{"message_id":"X","chat_jid":"nonsense"}`, true, http.StatusBadRequest},
		{"single: not connected", "/api/media/retry", http.MethodPost, valid, true, http.StatusServiceUnavailable},
		{"batch: no token", "/api/media/retry/batch", http.MethodPost, validBatch, false, http.StatusUnauthorized},
		{"batch: wrong method", "/api/media/retry/batch", http.MethodGet, "", true, http.StatusMethodNotAllowed},
		{"batch: bad json", "/api/media/retry/batch", http.MethodPost, "[", true, http.StatusBadRequest},
		{"batch: empty", "/api/media/retry/batch", http.MethodPost, `{"items":[]}`, true, http.StatusBadRequest},
		{"batch: too many", "/api/media/retry/batch", http.MethodPost, tooMany, true, http.StatusBadRequest},
		{"batch: invalid item", "/api/media/retry/batch", http.MethodPost, `{"items":[{"message_id":"X"}]}`, true, http.StatusBadRequest},
		{"batch: not connected", "/api/media/retry/batch", http.MethodPost, validBatch, true, http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "http://127.0.0.1:8080"+tc.path, strings.NewReader(tc.body))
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
}

// The single-message endpoint reports the outcome as JSON.
func TestMediaRetryResponse_JSONShape(t *testing.T) {
	body, err := json.Marshal(MediaRetryResponse{Success: true, MediaRetryResult: MediaRetryResult{
		MessageID: "X", ChatJID: "c", Status: mediaRetryResultDownloaded, Code: mediaRetryStatusDownloaded, Path: "/p", asked: true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"success":true,"message_id":"X","chat_jid":"c","status":"downloaded","code":"downloaded","path":"/p"}`
	if string(body) != want {
		t.Errorf("json = %s, want %s", body, want)
	}
}

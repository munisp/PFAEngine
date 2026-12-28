package advisor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

// fakeDoer scripts HTTP responses for the NLU/TTS client tests.
type fakeDoer struct {
	status int
	body   string
	err    error
	seen   []string
}

func (f *fakeDoer) Do(req *http.Request) (*http.Response, error) {
	f.seen = append(f.seen, req.Method+" "+req.URL.Path)
	if f.err != nil {
		return nil, f.err
	}
	return &http.Response{
		StatusCode: f.status,
		Body:       io.NopCloser(strings.NewReader(f.body)),
		Header:     http.Header{"Content-Type": {"application/json"}},
	}, nil
}

func TestNLUClientAdvise(t *testing.T) {
	d := &fakeDoer{status: 200, body: `{"intent":"balance_inquiry","lang":"pcm","slots":{"years":5},"reply_template_key":"balance_inquiry.pcm"}`}
	c := newNLUClient("http://nlu.test", d)
	res, err := c.advise(context.Background(), "wetin dey my account", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Intent != IntentBalanceInquiry || res.Lang != "pcm" || res.Slots["years"] != 5.0 {
		t.Fatalf("res = %+v", res)
	}
	if len(d.seen) != 1 || d.seen[0] != "POST /advise" {
		t.Fatalf("seen = %v", d.seen)
	}
}

func TestNLUClientTranscribeProviderUnset(t *testing.T) {
	d := &fakeDoer{status: 503, body: `{"error":{"code":"VOICE_PROVIDER_UNSET","message":"WHISPER_URL is not configured"}}`}
	c := newNLUClient("http://nlu.test", d)
	_, err := c.transcribe(context.Background(), "QUJD", "")
	if !errors.Is(err, ErrVoiceProviderUnset) {
		t.Fatalf("err = %v", err)
	}
}

func TestNLUClientUnreachable(t *testing.T) {
	d := &fakeDoer{err: errors.New("connection refused")}
	c := newNLUClient("http://nlu.test", d)
	if _, err := c.advise(context.Background(), "hi", ""); err == nil {
		t.Fatal("expected transport error")
	}
}

func TestNLUClientNotConfigured(t *testing.T) {
	c := newNLUClient("", &fakeDoer{})
	if c.configured() {
		t.Fatal("empty base must be unconfigured")
	}
}

func TestTTSClient(t *testing.T) {
	d := &fakeDoer{status: 200, body: `{"audio_b64":"U0hPUlQ="}`}
	c := newTTSClient("http://tts.test", d)
	if !c.configured() {
		t.Fatal("should be configured")
	}
	audio, err := c.speak(context.Background(), "hello", "en")
	if err != nil || audio != "U0hPUlQ=" {
		t.Fatalf("audio=%q err=%v", audio, err)
	}
	if d.seen[0] != "POST /speak" {
		t.Fatalf("seen = %v", d.seen)
	}
	if _, err := newTTSClient("http://tts.test", &fakeDoer{status: 200, body: `{}`}).speak(context.Background(), "x", "en"); err == nil {
		t.Fatal("empty audio must error")
	}
}

// voicePipelineDoer serves both /transcribe and /speak for the
// end-to-end voice test.
type voicePipelineDoer struct{ t *testing.T }

func (v voicePipelineDoer) Do(req *http.Request) (*http.Response, error) {
	var body string
	switch req.URL.Path {
	case "/transcribe":
		body = `{"text":"what is my balance","lang":"en","confidence":0.9}`
	case "/advise":
		body = `{"intent":"balance_inquiry","lang":"en","slots":{}}`
	case "/speak":
		body = `{"audio_b64":"QVVESU8="}`
	default:
		v.t.Fatalf("unexpected path %s", req.URL.Path)
	}
	return &http.Response{
		StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)),
		Header: http.Header{"Content-Type": {"application/json"}},
	}, nil
}

func TestVoiceEndToEndWithSidecar(t *testing.T) {
	e, err := New(Config{
		Backend:    &fakeBackend{balances: map[string]money.Kobo{}},
		NLUURL:     "http://nlu.test",
		TTSURL:     "http://tts.test",
		HTTPClient: voicePipelineDoer{t},
		Now:        func() time.Time { return time.Date(2025, 8, 1, 0, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	r, err := e.Voice(context.Background(), "t1", "m-1", "QUJD", "")
	if err != nil {
		t.Fatal(err)
	}
	if r.Intent != IntentBalanceInquiry || r.Lang != "en" {
		t.Fatalf("reply = %+v", r)
	}
	if r.AudioB64 != "QVVESU8=" {
		t.Fatalf("audio = %q", r.AudioB64)
	}
	if !strings.Contains(r.Text, "₦0.00") {
		t.Fatalf("text = %q", r.Text)
	}
}

// TestChatFallsBackWhenSidecarDown: text path degrades to the Go parser.
func TestChatFallsBackWhenSidecarDown(t *testing.T) {
	e, err := New(Config{
		Backend:    &fakeBackend{balances: map[string]money.Kobo{}},
		NLUURL:     "http://nlu.test",
		HTTPClient: &fakeDoer{err: errors.New("connection refused")},
	})
	if err != nil {
		t.Fatal(err)
	}
	r, err := e.Chat(context.Background(), "t1", "m-1", "what is my balance?", "")
	if err != nil {
		t.Fatal(err)
	}
	if r.Intent != IntentBalanceInquiry {
		t.Fatalf("intent = %s", r.Intent)
	}
}

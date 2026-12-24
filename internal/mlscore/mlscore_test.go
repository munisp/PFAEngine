package mlscore

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestScoreOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/score" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		json.NewEncoder(w).Encode(ScoreResponse{
			Score: 0.97, Threshold: 0.45, Flagged: true,
			Model: "fraudfusion:v1", Arm: "champion",
		})
	}))
	defer srv.Close()
	c := New(srv.URL)
	out, ok := c.Score(context.Background(), "mem-1", Txn{
		TxnID: "t1", MemberID: "mem-1", Kind: "withdrawal",
		AmountKobo: 900000000, Channel: "ussd", State: "KN",
		Day: 500, MinuteOfDay: 30, DeviceID: "dev-x",
	}, nil)
	if !ok || !out.Flagged || out.Score != 0.97 {
		t.Fatalf("got %+v ok=%v", out, ok)
	}
}

func TestScoreDegradedFailsClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"degraded": true, "score": nil, "reason": "no champion model registered",
		})
	}))
	defer srv.Close()
	_, ok := New(srv.URL).Score(context.Background(), "m", Txn{}, nil)
	if ok {
		t.Fatal("degraded service must fail closed")
	}
}

func TestScoreDownFailsClosed(t *testing.T) {
	c := New("http://127.0.0.1:1") // nothing listening
	_, ok := c.Score(context.Background(), "m", Txn{}, nil)
	if ok {
		t.Fatal("unreachable service must fail closed")
	}
}

func TestScoreTimeoutFailsClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2 * time.Second)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, ok := New(srv.URL).Score(ctx, "m", Txn{}, nil)
	if ok {
		t.Fatal("slow service must fail closed via client timeout")
	}
}

func TestHealth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"status": "ok", "champion": "fraudfusion:v3", "degraded": false,
		})
	}))
	defer srv.Close()
	v, err := New(srv.URL).Health(context.Background())
	if err != nil || v != "fraudfusion:v3" {
		t.Fatalf("got %q err=%v", v, err)
	}
}

// ---------------------------------------------------------------------------
// Sidecar bearer-token auth (Wave 3 transport security)
// ---------------------------------------------------------------------------

func TestScoreSendsBearerToken(t *testing.T) {
	t.Setenv("ML_SERVICE_TOKEN", "ml-secret")
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		json.NewEncoder(w).Encode(ScoreResponse{
			Score: 0.1, Threshold: 0.45, Model: "fraudfusion:v1", Arm: "champion",
		})
	}))
	defer srv.Close()
	c := New(srv.URL)
	if _, ok := c.Score(context.Background(), "mem-1", Txn{TxnID: "t1"}, nil); !ok {
		t.Fatal("score failed")
	}
	if gotAuth != "Bearer ml-secret" {
		t.Fatalf("Authorization = %q", gotAuth)
	}
}

func TestHealthSendsBearerToken(t *testing.T) {
	t.Setenv("ML_SERVICE_TOKEN", "ml-secret")
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		champ := "fraudfusion:v3"
		json.NewEncoder(w).Encode(map[string]any{
			"status": "ok", "champion": &champ, "degraded": false,
		})
	}))
	defer srv.Close()
	c := New(srv.URL)
	v, err := c.Health(context.Background())
	if err != nil || v != "fraudfusion:v3" {
		t.Fatalf("health = %q, %v", v, err)
	}
	if gotAuth != "Bearer ml-secret" {
		t.Fatalf("Authorization = %q", gotAuth)
	}
}

func TestScoreNoTokenSendsNoAuthHeader(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		json.NewEncoder(w).Encode(ScoreResponse{Score: 0.1, Threshold: 0.45})
	}))
	defer srv.Close()
	c := New(srv.URL)
	if _, ok := c.Score(context.Background(), "mem-1", Txn{TxnID: "t1"}, nil); !ok {
		t.Fatal("score failed")
	}
	if gotAuth != "" {
		t.Fatalf("dev-mode client must not send Authorization, got %q", gotAuth)
	}
}

func TestScoreUnauthorizedFailsClosed(t *testing.T) {
	t.Setenv("ML_SERVICE_TOKEN", "wrong")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error": "unauthorized"}`))
	}))
	defer srv.Close()
	c := New(srv.URL)
	if _, ok := c.Score(context.Background(), "mem-1", Txn{TxnID: "t1"}, nil); ok {
		t.Fatal("401 from ml-serve must fail closed (ok=false → rules fallback)")
	}
}

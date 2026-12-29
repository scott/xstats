package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	ledgesdk "github.com/scott/ledge/sdk"
)

type testLedgeBatch struct {
	Version int              `json:"version"`
	BatchID string           `json:"batch_id"`
	Events  []testLedgeEvent `json:"events"`
}

type testLedgeEvent struct {
	EventID        string          `json:"event_id"`
	EventTime      string          `json:"event_time"`
	SeverityNumber int             `json:"severity_number"`
	SeverityText   string          `json:"severity_text"`
	Message        string          `json:"message"`
	Attributes     json.RawMessage `json:"attributes"`
	TraceID        string          `json:"trace_id,omitempty"`
	SpanID         string          `json:"span_id,omitempty"`
}

type fakeLedgeServer struct {
	srv       *httptest.Server
	mu        sync.Mutex
	batches   []testLedgeBatch
	rawBodies []string
}

func startFakeLedgeServer(t *testing.T, wantToken string) *fakeLedgeServer {
	t.Helper()
	fl := &fakeLedgeServer{}
	fl.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != ledgesdk.NativePath {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+wantToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		var b testLedgeBatch
		if err := json.Unmarshal(body, &b); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		fl.mu.Lock()
		fl.batches = append(fl.batches, b)
		fl.rawBodies = append(fl.rawBodies, string(body))
		fl.mu.Unlock()

		now := time.Now().UTC()
		resp := map[string]any{
			"version":         1,
			"batch_id":        b.BatchID,
			"accepted":        len(b.Events),
			"first_ingest_id": "1",
			"last_ingest_id":  "1",
			"received_at":     now.Format(time.RFC3339Nano),
			"replay_until":    now.Add(48 * time.Hour).Format(time.RFC3339Nano),
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(fl.srv.Close)
	return fl
}

func (fl *fakeLedgeServer) events() []testLedgeEvent {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	var out []testLedgeEvent
	for _, b := range fl.batches {
		out = append(out, b.Events...)
	}
	return out
}

func (fl *fakeLedgeServer) allRawBodies() string {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	return strings.Join(fl.rawBodies, "\n")
}

func TestLedgeDisabledWhenUnset(t *testing.T) {
	t.Setenv("LEDGE_INGEST_URL", "")
	t.Setenv("LEDGE_INGEST_TOKEN", "")
	t.Setenv("LEDGE_INGEST_TOKEN_FILE", "")
	t.Setenv("LEDGE_ENV", "")
	t.Setenv("LEDGE_LEVEL", "")

	client, err := ledgesdk.InitFromEnv("xstats", "test-ingest-token-placeholder")
	if err != nil {
		t.Fatalf("InitFromEnv returned unexpected error: %v", err)
	}
	if client.Enabled() {
		t.Fatal("expected disabled Ledge client when LEDGE_INGEST_URL is unset")
	}

	restore := client.InstallDefault()
	defer restore()

	db := openTestDB(t)
	mux := newMux(db, "test-ingest-token-placeholder")
	wrapped := client.WrapHTTP(mux)

	rr := httptest.NewRecorder()
	wrapped.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/data", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/data status = %d, want 200", rr.Code)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown disabled client: %v", err)
	}
}

func TestLedgeEnabledHTTP5xxAndSecretScrubbing(t *testing.T) {
	const (
		ledgeTok  = "ledge-source-token-placeholder-000000000000"
		ingestTok = "xstats-ingest-token-placeholder-999999999999"
	)

	fake := startFakeLedgeServer(t, ledgeTok)
	tokPath := filepath.Join(t.TempDir(), "ledge.token")
	if err := os.WriteFile(tokPath, []byte(ledgeTok+"\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}

	t.Setenv("LEDGE_INGEST_URL", fake.srv.URL+ledgesdk.NativePath)
	t.Setenv("LEDGE_INGEST_TOKEN_FILE", tokPath)
	t.Setenv("LEDGE_INGEST_TOKEN", "")
	t.Setenv("LEDGE_ENV", "test")
	t.Setenv("LEDGE_LEVEL", "info")

	client, err := ledgesdk.InitFromEnv("xstats", ingestTok)
	if err != nil {
		t.Fatalf("InitFromEnv failed: %v", err)
	}
	if !client.Enabled() {
		t.Fatal("expected enabled Ledge client")
	}

	var logBuf bytes.Buffer
	prevOut := log.Writer()
	prevFlags := log.Flags()
	log.SetOutput(&logBuf)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}()

	restore := client.InstallDefault()
	defer restore()

	db := openTestDB(t)
	mux := newMux(db, ingestTok)
	handler := client.WrapHTTP(mux)

	// 1. Successful HTTP request logged with trace correlation.
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/data", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/data status = %d, want 200", rr.Code)
	}

	// 2. Log messages referencing XSTATS_INGEST_TOKEN must be scrubbed.
	log.Printf("ingest auth debug token=%s", ingestTok)
	slog.Info("structured note", "detail", "secret="+ingestTok)

	// 3. Real 5xx response from xstats mux tracked as an error event.
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	rr500 := httptest.NewRecorder()
	handler.ServeHTTP(rr500, httptest.NewRequest(http.MethodGet, "/api/post/12345", nil))
	if rr500.Code != http.StatusInternalServerError {
		t.Fatalf("GET /api/post/12345 on closed db status = %d, want 500", rr500.Code)
	}

	restore()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	raw := fake.allRawBodies()
	if raw == "" {
		t.Fatal("fake Ledge server received no batches")
	}
	if strings.Contains(raw, ingestTok) {
		t.Fatalf("XSTATS_INGEST_TOKEN leaked into shipped Ledge payload: %s", raw)
	}
	if strings.Contains(raw, ledgeTok) {
		t.Fatalf("LEDGE_INGEST_TOKEN leaked into shipped Ledge payload: %s", raw)
	}

	events := fake.events()
	var sawOK, saw500, sawScrubbedLog, sawScrubbedSlog bool
	for _, ev := range events {
		var attrs map[string]any
		if err := json.Unmarshal(ev.Attributes, &attrs); err != nil {
			t.Fatalf("unmarshal event attributes: %v", err)
		}
		appMap, _ := attrs["app"].(map[string]any)
		if appMap["name"] != "xstats" || appMap["env"] != "test" {
			t.Fatalf("unexpected app metadata on event %q: %#v", ev.Message, appMap)
		}

		method, _ := attrs["http.method"].(string)
		path, _ := attrs["http.path"].(string)
		status, _ := attrs["http.status"].(float64)

		if method == http.MethodGet && path == "/api/data" && status == http.StatusOK {
			if ev.TraceID == "" || ev.SpanID == "" {
				t.Fatalf("expected trace_id and span_id on HTTP 200 log, got trace=%q span=%q", ev.TraceID, ev.SpanID)
			}
			sawOK = true
		}

		if method == http.MethodGet && path == "/api/post/12345" && status == http.StatusInternalServerError {
			if ev.SeverityText != "ERROR" {
				t.Fatalf("5xx event severity_text = %q, want ERROR", ev.SeverityText)
			}
			if attrs["exception.type"] != "HTTP5xxError" {
				t.Fatalf("5xx event exception.type = %#v, want HTTP5xxError", attrs["exception.type"])
			}
			msg, _ := attrs["exception.message"].(string)
			if !strings.Contains(msg, "GET /api/post/12345 returned 500") {
				t.Fatalf("5xx event exception.message = %q", msg)
			}
			saw500 = true
		}

		if strings.Contains(ev.Message, "ingest auth debug token=[REDACTED]") {
			sawScrubbedLog = true
		}
		if ev.Message == "structured note" {
			if detail, _ := attrs["detail"].(string); detail == "secret=[REDACTED]" {
				sawScrubbedSlog = true
			}
		}
	}

	if !sawOK {
		t.Fatalf("missing HTTP 200 request log for GET /api/data; got %d events", len(events))
	}
	if !saw500 {
		t.Fatalf("missing HTTP 500 error-tracked event for GET /api/post/12345; got %d events", len(events))
	}
	if !sawScrubbedLog {
		t.Fatalf("missing scrubbed stdlib log event; got %d events", len(events))
	}
	if !sawScrubbedSlog {
		t.Fatalf("missing scrubbed slog event; got %d events", len(events))
	}
}

package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestCaptureBufferText(t *testing.T) {
	tests := []struct {
		name   string
		writes []string
		want   string
	}{
		{"empty", nil, ""},
		{"no newline", []string{"partial"}, ""},
		{"complete lines", []string{"first\nsecond\n"}, "first\nsecond"},
		{"drops partial tail", []string{"alpha\nbeta"}, "alpha"},
		{"trims blank edges", []string{"\nvalue\n\n"}, "value"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := &captureBuffer{}
			for _, write := range tc.writes {
				if _, err := b.Write([]byte(write)); err != nil {
					t.Fatal(err)
				}
			}
			if got := b.text(); got != tc.want {
				t.Errorf("text() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCaptureBufferWrapsToTail(t *testing.T) {
	b := &captureBuffer{}
	_, _ = b.Write([]byte("dropped\n"))
	_, _ = b.Write([]byte(strings.Repeat("x", maxCaptureBytes)))
	_, _ = b.Write([]byte("\nkept\n"))

	if got := b.text(); got != "kept" {
		t.Errorf("text() = %q, want %q", got, "kept")
	}
}

func TestCaptureBufferOversizedWrite(t *testing.T) {
	b := &captureBuffer{}
	_, _ = b.Write([]byte(strings.Repeat("a", maxCaptureBytes) + "\nlast\n"))

	if got := b.text(); got != "last" {
		t.Errorf("text() = %q, want %q", got, "last")
	}
}

func TestStripSingBoxTimestamp(t *testing.T) {
	cases := []struct {
		line string
		want string
	}{
		{"+0800 2024-01-02 15:04:05 INFO[0001] ready", "INFO[0001] ready"},
		{"-0700 2024-01-02 15:04:05 ERROR boot", "ERROR boot"},
		{"INFO[0001] ready", "INFO[0001] ready"},
		{"+0800 2024-01-02 15:04:05", "+0800 2024-01-02 15:04:05"},
	}

	for _, tc := range cases {
		if got := stripSingBoxTimestamp(tc.line); got != tc.want {
			t.Errorf("stripSingBoxTimestamp(%q) = %q, want %q", tc.line, got, tc.want)
		}
	}
}

func TestClassifyLogEntry(t *testing.T) {
	cases := []struct {
		line string
		want logEntryKind
	}{
		{"TRACE[0000] trace", lekTrace},
		{"DEBUG debug", lekDebug},
		{"INFO[0000] info", lekInfo},
		{"+0800 2024-01-02 15:04:05 WARN[0001] warn", lekWarn},
		{"ERROR[0000] error", lekError},
		{"FATAL[0000] fatal", lekFatal},
		{"PANIC[0000] panic", lekPanic},
		{"panic: boom", lekPanic},
		{"fatal error: boom", lekFatal},
		{"plain text", lekNone},
		{" INFO[0000] indented", lekNone},
	}

	for _, tc := range cases {
		if got := classifyLogEntry(tc.line); got != tc.want {
			t.Errorf("classifyLogEntry(%q) = %v, want %v", tc.line, got, tc.want)
		}
	}
}

func TestExtractCriticalError(t *testing.T) {
	if got := extractCriticalError(""); got != "" {
		t.Errorf("empty input = %q, want empty", got)
	}
	if got := extractCriticalError("INFO[0000] ok\nWARN[0001] hmm"); got != "" {
		t.Errorf("non-critical input = %q, want empty", got)
	}
	if got := extractCriticalError("FATAL[0000] early\nINFO[0001] later"); got != "" {
		t.Errorf("non-critical last entry = %q, want empty", got)
	}

	fatal := "INFO[0000] start\n+0800 2024-01-02 15:04:05 FATAL[0001] cannot start\n  listen tcp: address in use"
	wantFatal := "FATAL[0001] cannot start\r\n  listen tcp: address in use"
	if got := extractCriticalError(fatal); got != wantFatal {
		t.Errorf("fatal entry = %q, want %q", got, wantFatal)
	}

	panicText := "panic: runtime error\n\ngoroutine 1 [running]:\nmain.main()"
	wantPanic := "panic: runtime error\r\n\r\ngoroutine 1 [running]:\r\nmain.main()"
	if got := extractCriticalError(panicText); got != wantPanic {
		t.Errorf("panic entry = %q, want %q", got, wantPanic)
	}
}

func TestExtractCriticalErrorMihomo(t *testing.T) {
	// mihomo logrus output and legacy levels.
	logrusFatal := "time=\"2024-01-02T15:04:05Z\" level=info msg=\"start\"\ntime=\"2024-01-02T15:04:05Z\" level=fatal msg=\"Parse config error\""
	if got, want := extractCriticalError(logrusFatal), "time=\"2024-01-02T15:04:05Z\" level=fatal msg=\"Parse config error\""; got != want {
		t.Errorf("logrus fatal = %q, want %q", got, want)
	}

	legacyError := "INFO[0002] start\nERRO[0003] dial failed\nmore details"
	if got, want := extractCriticalError(legacyError), "ERRO[0003] dial failed\r\nmore details"; got != want {
		t.Errorf("legacy error = %q, want %q", got, want)
	}

	legacyFatal := "FATA[0001] early\nINFO[0002] later"
	if got, want := extractCriticalError(legacyFatal), "FATA[0001] early\r\nINFO[0002] later"; got != want {
		t.Errorf("legacy fatal = %q, want %q", got, want)
	}

	if got := extractCriticalError("level=info msg=ok"); got != "" {
		t.Errorf("non-critical mihomo output = %q, want empty", got)
	}
}

func TestExtractCriticalErrorXray(t *testing.T) {
	logText := "Xray 26.11.9 (Xray, Penetrates Everything.) abc (go1.27.3 windows/amd64)\n" +
		"A unified platform for anti-censorship.\n" +
		"2026/12/17 15:10:07.616394 [Info] infra/conf/serial: Reading config: &{Name:xray.json Format:json}\n" +
		"Failed to start: app/proxyman/inbound: failed to start proxy > Access is denied."
	want := "Failed to start: app/proxyman/inbound: failed to start proxy > Access is denied."
	if got := extractCriticalError(logText); got != want {
		t.Errorf("xray failure = %q, want %q", got, want)
	}

	running := "Xray 26.11.9 (Xray, Penetrates Everything.)\n2026/12/17 15:10:39.180610 [Warning] core: Xray 26.11.9 started\n"
	if got := extractCriticalError(running); got != "" {
		t.Errorf("healthy xray output = %q, want empty", got)
	}
}

func TestExtractCriticalErrorConcord(t *testing.T) {
	logText := "[INFO] RESTful API listening at: 127.0.0.1:9090\n" +
		"[WARNING] tun.dns-mode: key is not supported by this core and is ignored\n" +
		"[ERROR] load profile: rule 3: unknown type\n" +
		"[INFO] stopped"
	want := "[ERROR] load profile: rule 3: unknown type\r\n[INFO] stopped"
	if got := extractCriticalError(logText); got != want {
		t.Errorf("concord error = %q, want %q", got, want)
	}

	panicText := "[INFO] started\nthread 'main' panicked at src/main.rs:42:5:\nboom"
	if got := extractCriticalError(panicText); !strings.Contains(got, "panicked at") {
		t.Errorf("concord panic = %q, want panic line", got)
	}
}

func TestQuerySelectorSnapshot(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/proxies" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"proxies": {
				"机场中转": {"all": ["DIRECT", "香港01"], "now": "香港01"},
				"ChatGPT": {"all": ["DIRECT"], "now": "DIRECT"},
				"OTHER": {"all": ["X"], "now": "X"}
			}
		}`))
	}))
	defer server.Close()

	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	s := &coreSupervisor{api: newCoreAPIClient(clashAPIConfig{ExternalController: parsed.Host}, newLogger(""))}

	snapshot := s.querySelectorSnapshot([]string{"机场中转", "ChatGPT", "Missing"})

	if got := snapshot.States["机场中转"]; got != "香港01" {
		t.Errorf("now = %q, want 香港01", got)
	}
	if got := snapshot.Members["机场中转"]; len(got) != 2 || got[0] != "DIRECT" || got[1] != "香港01" {
		t.Errorf("members = %v", got)
	}
	if got := snapshot.States["ChatGPT"]; got != "DIRECT" {
		t.Errorf("ChatGPT now = %q, want DIRECT", got)
	}
	if _, ok := snapshot.States["Missing"]; ok {
		t.Error("unknown group should not produce a state")
	}
	if _, ok := snapshot.States["OTHER"]; ok {
		t.Error("unrequested group should not be included")
	}
}

func TestQuerySelectorSnapshotUnavailable(t *testing.T) {
	s := &coreSupervisor{api: newCoreAPIClient(clashAPIConfig{}, newLogger(""))}
	snapshot := s.querySelectorSnapshot([]string{"Proxy"})
	if len(snapshot.States) != 0 || len(snapshot.Members) != 0 {
		t.Errorf("snapshot should be empty without an API, got %+v", snapshot)
	}
}

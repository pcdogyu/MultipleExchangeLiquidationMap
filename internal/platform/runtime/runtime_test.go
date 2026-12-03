package runtime

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func withRuntimeGOOS(t *testing.T, value string) {
	t.Helper()
	prev := runtimeGOOS
	runtimeGOOS = value
	t.Cleanup(func() {
		runtimeGOOS = prev
	})
}

func TestHandleVersionReturnsGitMetadata(t *testing.T) {
	m := &Manager{
		run: func(name string, args ...string) ([]byte, error) {
			cmd := strings.Join(append([]string{name}, args...), " ")
			switch {
			case strings.Contains(cmd, "abbrev-ref HEAD"):
				return []byte("golangv2\n"), nil
			case strings.Contains(cmd, "rev-parse --short HEAD"):
				return []byte("abc123\n"), nil
			case strings.Contains(cmd, "show -s --format=%ci HEAD"):
				return []byte("2026-04-24 12:00:00 +0800\n"), nil
			default:
				t.Fatalf("unexpected command: %s", cmd)
				return nil, nil
			}
		},
		async: func(fn func()) { fn() },
	}

	req := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	rec := httptest.NewRecorder()
	m.HandleVersion(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if got := body["branch"]; got != "golangv2" {
		t.Fatalf("expected branch golangv2, got %v", got)
	}
	if got := body["commit_id"]; got != "abc123" {
		t.Fatalf("expected commit_id abc123, got %v", got)
	}
	if got := body["commit_time"]; got != "2026-04-24 12:00:00 +0800" {
		t.Fatalf("expected commit_time to be trimmed, got %v", got)
	}
}

func TestHandleVersionFallsBackToGitC(t *testing.T) {
	var sawGitC bool
	m := &Manager{
		run: func(name string, args ...string) ([]byte, error) {
			cmd := strings.Join(append([]string{name}, args...), " ")
			if strings.Contains(cmd, "git -C ") {
				sawGitC = true
			}
			switch {
			case !strings.Contains(cmd, "git -C "):
				return nil, assertAnError{}
			case strings.Contains(cmd, "abbrev-ref HEAD"):
				return []byte("golangv2\n"), nil
			case strings.Contains(cmd, "rev-parse --short HEAD"):
				return []byte("def4567\n"), nil
			case strings.Contains(cmd, "show -s --format=%ci HEAD"):
				return []byte("2026-05-15 11:19:14 +0800\n"), nil
			default:
				t.Fatalf("unexpected command: %s", cmd)
				return nil, nil
			}
		},
		async: func(fn func()) { fn() },
	}

	req := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	rec := httptest.NewRecorder()
	m.HandleVersion(rec, req)
	if !sawGitC {
		t.Fatal("expected git -C fallback to be used")
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if got := body["commit_id"]; got != "def4567" {
		t.Fatalf("expected commit_id def4567, got %v", got)
	}
}

type assertAnError struct{}

func (assertAnError) Error() string { return "expected error" }

func TestHandleUpgradeProgressBuildsResponse(t *testing.T) {
	withRuntimeGOOS(t, "linux")
	m := &Manager{
		run: func(name string, args ...string) ([]byte, error) {
			cmd := strings.Join(append([]string{name}, args...), " ")
			switch {
			case strings.Contains(cmd, "tail -n 260 /tmp/liqmap-upgrade.log"):
				return []byte("upgrade log"), nil
			case strings.Contains(cmd, "systemctl is-active --quiet"):
				return []byte("0\n"), nil
			case strings.Contains(cmd, "cat /tmp/liqmap-upgrade.exit"):
				return []byte("0\n"), nil
			default:
				t.Fatalf("unexpected command: %s", cmd)
				return nil, nil
			}
		},
		async: func(fn func()) { fn() },
	}

	req := httptest.NewRequest(http.MethodGet, "/api/upgrade/progress", nil)
	rec := httptest.NewRecorder()
	m.HandleUpgradeProgress(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if got := body["running"]; got != false {
		t.Fatalf("expected running=false, got %v", got)
	}
	if got := body["done"]; got != true {
		t.Fatalf("expected done=true, got %v", got)
	}
	if got := body["exit_code"]; got != "0" {
		t.Fatalf("expected exit_code 0, got %v", got)
	}
	if got := body["log"]; got != "upgrade log" {
		t.Fatalf("expected log payload, got %v", got)
	}
}

func TestHandleUpgradePullQueuesWork(t *testing.T) {
	withRuntimeGOOS(t, "linux")
	var ran bool
	m := &Manager{
		run: func(name string, args ...string) ([]byte, error) {
			ran = true
			if name != "bash" {
				t.Fatalf("expected bash command, got %s", name)
			}
			if len(args) < 2 || args[0] != "-lc" || !strings.Contains(args[1], "systemd-run --scope") {
				t.Fatalf("unexpected upgrade command: %v", args)
			}
			return nil, nil
		},
		async: func(fn func()) { fn() },
	}

	req := httptest.NewRequest(http.MethodPost, "/api/upgrade/pull", nil)
	rec := httptest.NewRecorder()
	m.HandleUpgradePull(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if !ran {
		t.Fatalf("expected upgrade command to run asynchronously")
	}
	if !strings.Contains(rec.Body.String(), "upgrade queued") {
		t.Fatalf("expected queued response, got %q", rec.Body.String())
	}
}

func TestHandleWindowsUpgradePullStartsDetachedWrapper(t *testing.T) {
	withRuntimeGOOS(t, "windows")
	t.Setenv("TEMP", t.TempDir())
	var started bool
	m := &Manager{
		run: func(name string, args ...string) ([]byte, error) {
			started = true
			if name != "powershell.exe" {
				t.Fatalf("expected PowerShell launcher, got %s", name)
			}
			joined := strings.Join(args, " ")
			if !strings.Contains(joined, "Start-Process") || !strings.Contains(joined, "-WindowStyle Hidden") || !strings.Contains(joined, "liqmap-upgrade-run.bat") {
				t.Fatalf("unexpected detached upgrade command: %v", args)
			}
			return []byte("1234"), nil
		},
	}

	req := httptest.NewRequest(http.MethodPost, "/api/upgrade/pull", nil)
	rec := httptest.NewRecorder()
	m.HandleUpgradePull(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !started {
		t.Fatal("expected detached Windows upgrade wrapper to start")
	}
	if !strings.Contains(rec.Body.String(), "upgrade queued") {
		t.Fatalf("expected queued response, got %q", rec.Body.String())
	}
}

func TestHandleLogsFiltersAndPaginates(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "server.log")
	content := strings.Join([]string{
		"2026/05/15 10:00:00 dashboard listening on http://127.0.0.1:80",
		"2026/05/15 10:01:00 telegram request retry 2/5 for sendMessage",
		"2026/05/15 10:02:00 telegram command polling failed: timeout",
		"2026/05/15 10:03:00 heartbeat: server alive addr=:80",
	}, "\n")
	if err := os.WriteFile(logPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write log: %v", err)
	}
	t.Setenv("DEBUG_LOG", logPath)

	req := httptest.NewRequest(http.MethodGet, "/api/logs?level=error&q=telegram&page=1&limit=20", nil)
	rec := httptest.NewRecorder()
	New(false).HandleLogs(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var body struct {
		Total int `json:"total"`
		Rows  []struct {
			Level   string `json:"level"`
			Message string `json:"message"`
		} `json:"rows"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if body.Total != 1 || len(body.Rows) != 1 {
		t.Fatalf("expected one filtered row, got total=%d rows=%d", body.Total, len(body.Rows))
	}
	if body.Rows[0].Level != "error" || !strings.Contains(body.Rows[0].Message, "polling failed") {
		t.Fatalf("unexpected row: %+v", body.Rows[0])
	}
}

func TestHandleVersionRejectsWrongMethod(t *testing.T) {
	m := New(false)

	req := httptest.NewRequest(http.MethodPost, "/api/version", nil)
	rec := httptest.NewRecorder()
	m.HandleVersion(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rec.Code)
	}
}

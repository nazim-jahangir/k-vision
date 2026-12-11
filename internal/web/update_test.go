package web

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/njahangirov/kube-console/internal/update"
)

// The page names the version it showed; the server installs only if that is still
// the latest release, never without the token, and the test never restarts anything.
func TestUpdateInstallChecksAgain(t *testing.T) {
	_, h := testServer(t)
	hdr := map[string]string{"X-KC-Token": "tok", "Origin": "http://127.0.0.1:7788"}
	var installed []string
	restarted := make(chan string, 1)
	oc, oi, or := checkUpdate, installUpdate, restartAfterUpdate
	t.Cleanup(func() { checkUpdate, installUpdate, restartAfterUpdate = oc, oi, or })
	checkUpdate = func(context.Context) (*update.Status, *update.Release, error) {
		return &update.Status{Current: "1.0.5", Latest: "1.0.6", Available: true, CanInstall: true, Target: "/Applications/K-Vision.app"},
			&update.Release{Tag: "1.0.6"}, nil
	}
	installUpdate = func(_ context.Context, r *update.Release, _ func(string)) (*update.Result, error) {
		installed = append(installed, r.Version())
		return &update.Result{Version: r.Version(), Target: "/Applications/K-Vision.app", Kv: "kv"}, nil
	}
	restartAfterUpdate = func(kv string) { restarted <- kv }

	if w := do(h, "POST", "/api/update/install", `{"version":"1.0.6"}`, map[string]string{"Origin": "http://127.0.0.1:7788"}); w.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", w.Code)
	}
	if w := do(h, "POST", "/api/update/install", `{"version":"1.0.7"}`, hdr); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "not the latest") {
		t.Fatalf("stale version: %d %s", w.Code, w.Body)
	}
	if w := do(h, "POST", "/api/update/install", `{}`, hdr); w.Code != http.StatusBadRequest {
		t.Fatalf("no version: %d", w.Code)
	}
	if len(installed) != 0 {
		t.Fatalf("installed on a refused request: %v", installed)
	}
	w := do(h, "POST", "/api/update/install", `{"version":"1.0.6"}`, hdr)
	if w.Code != http.StatusOK || len(installed) != 1 || !strings.Contains(w.Body.String(), `"restarting":true`) {
		t.Fatalf("install: %d %s %v", w.Code, w.Body, installed)
	}
	select { // the restart runs in a goroutine after the answer
	case kv := <-restarted:
		if kv != "kv" {
			t.Fatalf("restarted %q", kv)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no restart after the install")
	}
	if w := do(h, "GET", "/api/update/check", "", hdr); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"latest":"1.0.6"`) {
		t.Fatalf("check: %d %s", w.Code, w.Body)
	}
}

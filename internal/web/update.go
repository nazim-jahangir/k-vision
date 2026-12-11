package web

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os/exec"
	"runtime"
	"sync"
	"time"

	"github.com/njahangirov/kube-console/internal/update"
)

// Check for Updates (app menu, Settings). The page asks /api/update/check, shows
// what it found, and on "Install and restart" posts the version it showed to
// /api/update/install. The server checks GitHub again rather than trusting the page.
var (
	updateMu sync.Mutex // one install at a time
	// Swapped by tests: an install must not restart the test process.
	restartAfterUpdate = func(kv string) {
		time.Sleep(700 * time.Millisecond) // let the answer reach the page first
		if err := update.Restart(kv); err != nil {
			log.Printf("update: restart failed: %v (run kv restart)", err)
		}
	}
	checkUpdate   = update.Check
	installUpdate = update.Install
)

func (s *server) updateCheck(r *http.Request) (any, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	st, _, err := checkUpdate(ctx)
	return st, err
}

func (s *server) updateInstall(r *http.Request) (any, error) {
	var in struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Version == "" {
		return nil, fmt.Errorf("%w: version missing", errBadRequest)
	}
	if !updateMu.TryLock() {
		return nil, fmt.Errorf("%w: an update is already being installed", errBadRequest)
	}
	defer updateMu.Unlock()
	// Not tied to the request: closing the dialog must not leave half an install.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	st, rel, err := checkUpdate(ctx)
	if err != nil {
		return nil, err
	}
	if !st.Available || st.Latest != in.Version {
		return nil, fmt.Errorf("%w: %s is not the latest release any more (latest: %s); check again", errBadRequest, in.Version, st.Latest)
	}
	if !st.CanInstall {
		return nil, fmt.Errorf("can't update this copy: %s", st.Reason)
	}
	log.Printf("update: installing %s over %s", st.Latest, st.Target)
	res, err := installUpdate(ctx, rel, func(m string) { log.Printf("update: %s", m) })
	if err != nil {
		log.Printf("update: failed: %v", err)
		return nil, err
	}
	log.Printf("update: %s installed at %s; restarting", res.Version, res.Target)
	go restartAfterUpdate(res.Kv)
	return map[string]any{"ok": true, "version": res.Version, "target": res.Target, "restarting": true}, nil
}

// openReleases opens the releases page in the default browser (the native window
// doesn't follow links out). The address is fixed; the page can't pass one.
func (s *server) openReleases(*http.Request) (any, error) {
	u := "https://github.com/" + update.Repo + "/releases/latest"
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	return map[string]any{"ok": "opened", "url": u}, cmd.Start()
}

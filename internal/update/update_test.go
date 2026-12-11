package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"1.0.6", "1.0.5", true}, {"1.0.10", "1.0.9", true}, {"v2.0.0", "1.9.9", true},
		{"1.0.5", "1.0.5", false}, {"1.0.4", "1.0.5", false}, {"1.0", "1.0.0", false}, {"x.y.z", "1.0.0", false},
	} {
		if got := Newer(c.a, c.b); got != c.want {
			t.Errorf("Newer(%s, %s) = %v", c.a, c.b, got)
		}
	}
}

func TestCleanNotes(t *testing.T) {
	body := "## Download\n\n| Your computer | File |\n|---|---|\n| Mac | `x.dmg` |\n\nStep-by-step instructions: [INSTALL.md](u).\n" +
		"The Mac app isn't notarized.\n\n\n**Full Changelog**: https://github.com/x/compare/1.0.4...1.0.5"
	if got := cleanNotes(body); got != "" {
		t.Fatalf("boilerplate kept: %q", got)
	}
	body = "## Download\n| a | b |\n\n## What's Changed\n* Pod Details tab by @me\n\n**Full Changelog**: u"
	if got := cleanNotes(body); got != "## What's Changed\n* Pod Details tab by @me" {
		t.Fatalf("notes: %q", got)
	}
}

func TestSumFor(t *testing.T) {
	h := strings.Repeat("ab", 32)
	sums := h + "  K-Vision-1.0.6-macos.zip\n" + strings.Repeat("cd", 32) + " *K-Vision-1.0.6-linux-amd64.tar.gz\n"
	if got, err := sumFor(sums, "K-Vision-1.0.6-macos.zip"); err != nil || got != h {
		t.Fatalf("macos: %q %v", got, err)
	}
	if _, err := sumFor(sums, "K-Vision-1.0.6-linux-amd64.tar.gz"); err != nil {
		t.Fatalf("binary-mode line: %v", err)
	}
	if _, err := sumFor(sums, "K-Vision-1.0.6-windows-amd64.zip"); err == nil {
		t.Fatal("missing file found")
	}
}

// fakeGitHub serves releases/latest plus the release files over https, and points
// the package at it. files maps a file name to its bytes; sums overrides SHA256SUMS.
func fakeGitHub(t *testing.T, tag string, files map[string][]byte, sums string) {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/"+Repo+"/releases/latest" {
			rel := map[string]any{"tag_name": tag, "html_url": "https://github.com/" + Repo + "/releases/tag/" + tag,
				"body": "What's new", "published_at": "2026-12-10T10:00:00Z"}
			var assets []map[string]any
			for name, b := range files {
				assets = append(assets, map[string]any{"name": name, "size": len(b), "browser_download_url": srv.URL + "/dl/" + name})
			}
			assets = append(assets, map[string]any{"name": "SHA256SUMS", "size": len(sums), "browser_download_url": srv.URL + "/dl/SHA256SUMS"})
			rel["assets"] = assets
			_ = json.NewEncoder(w).Encode(rel)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/dl/")
		if name == "SHA256SUMS" {
			fmt.Fprint(w, sums)
			return
		}
		if b, ok := files[name]; ok {
			_, _ = w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	oldAPI, oldClient, oldTrust := apiBase, client, trustedHost
	apiBase, client = srv.URL, srv.Client()
	trustedHost = func(h string) bool { return h == "127.0.0.1" }
	t.Cleanup(func() { apiBase, client, trustedHost = oldAPI, oldClient, oldTrust })
}

func sumLine(name string, b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]) + "  " + name + "\n"
}

// realTemp is t.TempDir() with links resolved (/var -> /private/var on macOS), the
// way the updater sees the running kv.
func realTemp(t *testing.T) string {
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// script is a stand-in kv that answers --version.
func script(v string) []byte { return []byte("#!/bin/sh\necho k-vision " + v + "\n") }

func tgz(t *testing.T, files map[string][]byte) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, b := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(b)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write(b)
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

// pretend: this build is version cur, running as exe, on a Linux machine.
func pretend(t *testing.T, cur, exe, os_ string) {
	oc, oe, og, oa := current, executable, goos, goarch
	current = func() string { return cur }
	executable = func() (string, error) { return exe, nil }
	goos, goarch = os_, "amd64"
	t.Cleanup(func() { current, executable, goos, goarch = oc, oe, og, oa })
}

func installedBinary(t *testing.T, v string) string {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell scripts as stand-in binaries")
	}
	dir := filepath.Join(realTemp(t), "bin")
	_ = os.MkdirAll(dir, 0o755)
	exe := filepath.Join(dir, "kv")
	if err := os.WriteFile(exe, script(v), 0o755); err != nil {
		t.Fatal(err)
	}
	return exe
}

func TestCheck(t *testing.T) {
	exe := installedBinary(t, "1.0.6")
	pretend(t, "1.0.6", exe, "linux")
	pkg := tgz(t, map[string][]byte{"K-Vision-1.0.7-linux-amd64/kv": script("1.0.7")})
	fakeGitHub(t, "v1.0.7", map[string][]byte{"K-Vision-1.0.7-linux-amd64.tar.gz": pkg}, sumLine("K-Vision-1.0.7-linux-amd64.tar.gz", pkg))
	st, _, err := Check(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !st.Available || !st.CanInstall || st.Latest != "1.0.7" || st.Current != "1.0.6" || st.Target != exe || st.Published != "2026-12-10" || st.Notes != "What's new" {
		t.Fatalf("status: %+v", st)
	}
	// Up to date.
	pretend(t, "1.0.7", exe, "linux")
	if st, _, _ := Check(context.Background()); st.Available {
		t.Fatalf("1.0.7 offered to 1.0.7: %+v", st)
	}
	// No file for this platform.
	pretend(t, "1.0.6", exe, "windows")
	if st, _, _ := Check(context.Background()); !st.Available || st.CanInstall || !strings.Contains(st.Reason, "windows-amd64.zip") {
		t.Fatalf("missing asset: %+v", st)
	}
	// A go run build never replaces itself.
	pretend(t, "1.0.6", "/tmp/go-build123/b001/exe/kv", "linux")
	if st, _, _ := Check(context.Background()); st.CanInstall || !strings.Contains(st.Reason, "development build") {
		t.Fatalf("dev build: %+v", st)
	}
}

func TestInstallBinary(t *testing.T) {
	exe := installedBinary(t, "1.0.6")
	pretend(t, "1.0.6", exe, "linux")
	pkg := tgz(t, map[string][]byte{"K-Vision-1.0.7-linux-amd64/install.sh": []byte("x"), "K-Vision-1.0.7-linux-amd64/kv": script("1.0.7")})
	fakeGitHub(t, "1.0.7", map[string][]byte{"K-Vision-1.0.7-linux-amd64.tar.gz": pkg}, sumLine("K-Vision-1.0.7-linux-amd64.tar.gz", pkg))
	_, rel, err := Check(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var said []string
	res, err := Install(context.Background(), rel, func(s string) { said = append(said, s) })
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); !bytes.Equal(b, script("1.0.7")) || res.Kv != exe || res.Version != "1.0.7" {
		t.Fatalf("not replaced: %q %+v", b, res)
	}
	if fi, _ := os.Stat(exe); fi.Mode()&0o111 == 0 {
		t.Fatal("new kv is not executable")
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), ".k-vision-*"))
	if len(leftovers) != 0 || len(said) < 2 {
		t.Fatalf("leftovers %v, progress %v", leftovers, said)
	}
}

// A bad checksum, a kv that reports another version, or a release that isn't newer
// change nothing.
func TestInstallRefuses(t *testing.T) {
	for _, c := range []struct {
		name, tag, newV string
		badSum          bool
		want            string
	}{
		{"checksum", "1.0.7", "1.0.7", true, "does not match SHA256SUMS"},
		{"wrong version inside", "1.0.7", "1.0.5", false, `says it is "1.0.5"`},
		{"not newer", "1.0.6", "1.0.6", false, "not newer"},
	} {
		t.Run(c.name, func(t *testing.T) {
			exe := installedBinary(t, "1.0.6")
			pretend(t, "1.0.6", exe, "linux")
			name := "K-Vision-" + c.tag + "-linux-amd64.tar.gz"
			pkg := tgz(t, map[string][]byte{"K-Vision-" + c.tag + "-linux-amd64/kv": script(c.newV)})
			sums := sumLine(name, pkg)
			if c.badSum {
				sums = sumLine(name, []byte("something else"))
			}
			fakeGitHub(t, c.tag, map[string][]byte{name: pkg}, sums)
			_, rel, err := Check(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			_, err = Install(context.Background(), rel, nil)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v, want %q", err, c.want)
			}
			if b, _ := os.ReadFile(exe); !bytes.Equal(b, script("1.0.6")) {
				t.Fatal("old kv was changed")
			}
			if left, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), ".k-vision-*")); len(left) != 0 {
				t.Fatalf("leftovers %v", left)
			}
		})
	}
}

func TestOnlyGitHubOverHTTPS(t *testing.T) {
	for _, u := range []string{"http://github.com/x", "https://evil.example/x", "https://github.com.evil.example/x"} {
		if allowed(u) == nil {
			t.Errorf("allowed %s", u)
		}
	}
	for _, u := range []string{"https://github.com/" + Repo + "/releases/download/1.0.5/SHA256SUMS", "https://release-assets.githubusercontent.com/x"} {
		if err := allowed(u); err != nil {
			t.Errorf("refused %s: %v", u, err)
		}
	}
	// A redirect away from GitHub is refused too.
	far := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "payload") }))
	defer far.Close()
	near := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, strings.Replace(far.URL, "127.0.0.1", "localhost", 1)+"/x", http.StatusFound)
	}))
	defer near.Close()
	oldClient, oldTrust := client, trustedHost
	client, trustedHost = near.Client(), func(h string) bool { return h == "127.0.0.1" }
	defer func() { client, trustedHost = oldClient, oldTrust }()
	var buf bytes.Buffer
	if err := fetch(context.Background(), near.URL+"/start", 1<<20, &buf); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("redirect to another host: %v (%q)", err, buf.String())
	}
}

// The macOS path: the whole K-Vision.app is swapped, unpacked by ditto.
func TestInstallApp(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("needs ditto (macOS)")
	}
	mkApp := func(dir, v string) string {
		app := filepath.Join(dir, "K-Vision.app")
		_ = os.MkdirAll(filepath.Join(app, "Contents", "MacOS"), 0o755)
		_ = os.WriteFile(filepath.Join(app, "Contents", "MacOS", "kv"), script(v), 0o755)
		_ = os.WriteFile(filepath.Join(app, "Contents", "Info.plist"), []byte("version "+v), 0o644)
		return app
	}
	apps := filepath.Join(realTemp(t), "Applications")
	old := mkApp(apps, "1.0.6")
	pretend(t, "1.0.6", filepath.Join(old, "Contents", "MacOS", "kv"), "darwin")

	stage := filepath.Join(t.TempDir(), "K-Vision-1.0.7-macos")
	mkApp(stage, "1.0.7")
	zipPath := filepath.Join(t.TempDir(), "K-Vision-1.0.7-macos.zip")
	if b, err := exec.Command("ditto", "-c", "-k", "--keepParent", stage, zipPath).CombinedOutput(); err != nil {
		t.Fatalf("ditto: %v %s", err, b)
	}
	z, _ := os.ReadFile(zipPath)
	fakeGitHub(t, "1.0.7", map[string][]byte{"K-Vision-1.0.7-macos.zip": z}, sumLine("K-Vision-1.0.7-macos.zip", z))
	st, rel, err := Check(context.Background())
	if err != nil || !st.CanInstall || st.Target != old {
		t.Fatalf("check: %+v %v", st, err)
	}
	res, err := Install(context.Background(), rel, nil)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(old, "Contents", "Info.plist")); string(b) != "version 1.0.7" {
		t.Fatalf("bundle not replaced: %q", b)
	}
	if res.Kv != filepath.Join(old, "Contents", "MacOS", "kv") {
		t.Fatalf("restart kv: %s", res.Kv)
	}
	if left, _ := filepath.Glob(filepath.Join(apps, ".k-vision-*")); len(left) != 0 {
		t.Fatalf("leftovers %v", left)
	}
}

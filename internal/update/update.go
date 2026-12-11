// Package update checks GitHub for a newer K-Vision release and installs it in place
// of the running one: the whole K-Vision.app on macOS (the kv on the PATH is a link
// into it, so the CLI moves with it), or the kv / kv.exe binary elsewhere.
//
// Every file is checked against the release's SHA256SUMS, and the new kv must report
// the expected version before anything is replaced. The old copy is only removed
// once the new one is in place; a failed swap puts the old one back.
package update

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/njahangirov/kube-console/internal/version"
)

// Repo is where releases are published (see .github/workflows/release.yml).
const Repo = "nazim-jahangir/k-vision"

const maxAsset = 300 << 20 // the macOS zip is ~20 MB; anything this big is not ours

// Swapped by tests.
var (
	apiBase    = "https://api.github.com"
	current    = func() string { return version.Number }
	executable = os.Executable
	goos       = runtime.GOOS
	goarch     = runtime.GOARCH
	// Release files come from github.com, which redirects to its download hosts.
	trustedHost = func(h string) bool {
		return h == "github.com" || h == "api.github.com" || strings.HasSuffix(h, ".githubusercontent.com")
	}
	client = &http.Client{Timeout: 10 * time.Minute}
)

// Release is the part of GitHub's release JSON that matters here.
type Release struct {
	Tag       string    `json:"tag_name"`
	Name      string    `json:"name"`
	URL       string    `json:"html_url"`
	Body      string    `json:"body"`
	Published time.Time `json:"published_at"`
	Draft     bool      `json:"draft"`
	Pre       bool      `json:"prerelease"`
	Assets    []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
		Size int64  `json:"size"`
	} `json:"assets"`
}

// Version is the tag without a leading "v".
func (r *Release) Version() string { return strings.TrimPrefix(r.Tag, "v") }

func (r *Release) asset(name string) (string, int64, bool) {
	for _, a := range r.Assets {
		if a.Name == name {
			return a.URL, a.Size, true
		}
	}
	return "", 0, false
}

// Status is what the window and `kv update` show.
type Status struct {
	Current    string `json:"current"`
	Latest     string `json:"latest"`
	Available  bool   `json:"available"`
	ReleaseURL string `json:"releaseUrl,omitempty"`
	Published  string `json:"published,omitempty"`
	Notes      string `json:"notes,omitempty"`
	CanInstall bool   `json:"canInstall"`
	Reason     string `json:"reason,omitempty"` // why this copy can't update itself
	Target     string `json:"target,omitempty"` // what an install replaces
}

// Check asks GitHub for the latest release (drafts and pre-releases are never
// "latest") and compares it with this build.
func Check(ctx context.Context) (*Status, *Release, error) {
	rel, err := latest(ctx)
	if err != nil {
		return nil, nil, err
	}
	st := &Status{Current: current(), Latest: rel.Version(), ReleaseURL: rel.URL, Notes: cleanNotes(rel.Body)}
	if !rel.Published.IsZero() {
		st.Published = rel.Published.Format("2006-01-02")
	}
	st.Available = Newer(rel.Version(), st.Current)
	if !st.Available {
		return st, rel, nil
	}
	t, err := findTarget()
	switch {
	case err != nil:
		st.Reason = err.Error()
	default:
		st.Target = t.path
		if _, _, ok := rel.asset(assetName(rel.Version())); !ok {
			st.Reason = "the release has no " + assetName(rel.Version()) + " file"
		} else if _, _, ok := rel.asset("SHA256SUMS"); !ok {
			st.Reason = "the release has no SHA256SUMS, so its files can't be checked"
		} else {
			st.CanInstall = true
		}
	}
	return st, rel, nil
}

// cleanNotes keeps what is new in a release and drops what release.yml writes into
// every one: the "## Download" table with its install hints, and the "Full
// Changelog" compare link (the releases page has both).
func cleanNotes(body string) string {
	var keep []string
	skipping := false
	for _, line := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "#"):
			skipping = strings.EqualFold(strings.TrimSpace(strings.TrimLeft(t, "#")), "Download")
		case strings.HasPrefix(t, "**Full Changelog**"):
			continue
		}
		if !skipping {
			keep = append(keep, line)
		}
	}
	return strings.TrimSpace(strings.Join(keep, "\n"))
}

func latest(ctx context.Context) (*Release, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", apiBase+"/repos/"+Repo+"/releases/latest", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "k-vision/"+current())
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach GitHub: %w", err)
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusNotFound:
		return nil, errors.New("no release has been published yet")
	case res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusTooManyRequests:
		return nil, errors.New("GitHub refused the check (rate limit: 60 checks an hour per address); try again later")
	case res.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("GitHub answered %s", res.Status)
	}
	var rel Release
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&rel); err != nil {
		return nil, fmt.Errorf("unreadable answer from GitHub: %w", err)
	}
	if parse(rel.Version()) == nil {
		return nil, fmt.Errorf("the latest release %q is not a version number", rel.Tag)
	}
	return &rel, nil
}

// Newer reports whether version a is later than b ("1.0.10" > "1.0.9").
func Newer(a, b string) bool {
	x, y := parse(a), parse(b)
	if x == nil || y == nil {
		return false
	}
	for i := 0; i < 3; i++ {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return false
}

func parse(v string) []int {
	p := strings.Split(strings.TrimPrefix(strings.TrimSpace(v), "v"), ".")
	if len(p) != 3 {
		return nil
	}
	out := make([]int, 3)
	for i, s := range p {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return nil
		}
		out[i] = n
	}
	return out
}

// assetName is this platform's file in a release (names from release.yml).
func assetName(v string) string {
	switch goos {
	case "darwin":
		return "K-Vision-" + v + "-macos.zip"
	case "windows":
		return "K-Vision-" + v + "-windows-" + goarch + ".zip"
	default:
		return "K-Vision-" + v + "-" + goos + "-" + goarch + ".tar.gz"
	}
}

// target is what gets replaced: an app bundle or a single binary.
type target struct {
	app  bool
	path string // the .app, or the binary
}

func findTarget() (*target, error) {
	exe, err := executable()
	if err != nil {
		return nil, err
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	if strings.Contains(exe, string(filepath.Separator)+"go-build") {
		return nil, errors.New("this is a development build (go run); install a release instead")
	}
	t := &target{path: exe}
	if goos == "darwin" {
		if i := strings.Index(exe, ".app/Contents/MacOS/"); i > 0 {
			t = &target{app: true, path: exe[:i+4]}
		}
	}
	// The new copy is staged next to the old one, so the swap is a rename.
	probe, err := os.CreateTemp(filepath.Dir(t.path), ".k-vision-write-check-")
	if err != nil {
		return nil, fmt.Errorf("no permission to replace %s (install the new release with its install script)", t.path)
	}
	probe.Close()
	os.Remove(probe.Name())
	return t, nil
}

// Result says what was installed, and which kv to start for the restart.
type Result struct {
	Version string `json:"version"`
	Target  string `json:"target"`
	Kv      string `json:"-"`
}

// Install downloads rel for this platform, checks it, and puts it in place of the
// running copy. say gets short progress lines (may be nil).
func Install(ctx context.Context, rel *Release, say func(string)) (*Result, error) {
	if say == nil {
		say = func(string) {}
	}
	CleanupOld()
	v := rel.Version()
	if !Newer(v, current()) {
		return nil, fmt.Errorf("%s is not newer than this build (%s)", v, current())
	}
	t, err := findTarget()
	if err != nil {
		return nil, err
	}
	name := assetName(v)
	fileURL, size, ok := rel.asset(name)
	if !ok {
		return nil, fmt.Errorf("the release has no %s", name)
	}
	sumsURL, _, ok := rel.asset("SHA256SUMS")
	if !ok {
		return nil, errors.New("the release has no SHA256SUMS, so its files can't be checked")
	}

	work, err := os.MkdirTemp(filepath.Dir(t.path), ".k-vision-update-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)

	var sums strings.Builder
	if err := fetch(ctx, sumsURL, 1<<20, &sums); err != nil {
		return nil, fmt.Errorf("SHA256SUMS: %w", err)
	}
	want, err := sumFor(sums.String(), name)
	if err != nil {
		return nil, err
	}
	say(fmt.Sprintf("Downloading %s (%.1f MB)…", name, float64(size)/1e6))
	archive := filepath.Join(work, name)
	f, err := os.Create(archive)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	err = fetch(ctx, fileURL, maxAsset, io.MultiWriter(f, h))
	f.Close()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return nil, fmt.Errorf("%s does not match SHA256SUMS (got %s, want %s); nothing was changed", name, got, want)
	}
	say("Checksum OK. Unpacking…")

	var staged, kv string // staged = new app or binary; kv = the new kv inside it
	if t.app {
		staged, err = unpackApp(ctx, archive, work)
		kv = filepath.Join(staged, "Contents", "MacOS", "kv")
	} else {
		staged, err = unpackBinary(archive, work)
		kv = staged
	}
	if err != nil {
		return nil, err
	}
	if err := checkVersion(ctx, kv, v); err != nil {
		return nil, err
	}
	say("Replacing " + t.path + "…")
	if err := swap(t.path, staged, work); err != nil {
		return nil, err
	}
	res := &Result{Version: v, Target: t.path, Kv: t.path}
	if t.app {
		res.Kv = filepath.Join(t.path, "Contents", "MacOS", "kv")
	}
	return res, nil
}

// fetch GETs a release URL over https from GitHub only (redirects included) into w,
// at most max bytes.
func fetch(ctx context.Context, raw string, max int64, w io.Writer) error {
	if err := allowed(raw); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "GET", raw, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "k-vision/"+current())
	c := *client
	c.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if len(via) > 5 {
			return errors.New("too many redirects")
		}
		return allowed(r.URL.String())
	}
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("download answered %s", res.Status)
	}
	n, err := io.Copy(w, io.LimitReader(res.Body, max+1))
	if err != nil {
		return err
	}
	if n > max {
		return errors.New("file is larger than expected")
	}
	return nil
}

func allowed(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "https" || !trustedHost(u.Hostname()) {
		return fmt.Errorf("refusing to download from %s (not GitHub over https)", u.Host)
	}
	return nil
}

// sumFor finds name's checksum in a sha256sum listing ("<hex>  <name>").
func sumFor(sums, name string) (string, error) {
	sc := bufio.NewScanner(strings.NewReader(sums))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name && len(f[0]) == 64 {
			return strings.ToLower(f[0]), nil
		}
	}
	return "", fmt.Errorf("SHA256SUMS has no line for %s", name)
}

// unpackApp extracts the macOS zip with ditto (keeps the bundle's links, modes and
// signature) and returns the K-Vision.app inside it.
func unpackApp(ctx context.Context, archive, work string) (string, error) {
	out := filepath.Join(work, "unpacked")
	if b, err := exec.CommandContext(ctx, "ditto", "-x", "-k", archive, out).CombinedOutput(); err != nil {
		return "", fmt.Errorf("unpacking: %v %s", err, strings.TrimSpace(string(b)))
	}
	for _, pattern := range []string{"K-Vision.app", "*/K-Vision.app"} {
		if m, _ := filepath.Glob(filepath.Join(out, pattern)); len(m) == 1 {
			// Downloaded by us, not a browser, so there is no quarantine flag; clear it
			// anyway in case the zip carried one.
			_ = exec.Command("xattr", "-dr", "com.apple.quarantine", m[0]).Run()
			return m[0], nil
		}
	}
	return "", errors.New("the download has no K-Vision.app in it")
}

// unpackBinary pulls kv / kv.exe out of the release archive. On macOS without an app
// bundle (a plain kv binary) it takes the kv from inside the zipped app.
func unpackBinary(archive, work string) (string, error) {
	want := "kv"
	if goos == "windows" {
		want = "kv.exe"
	}
	match := func(p string) bool {
		p = filepath.ToSlash(p)
		if goos == "darwin" {
			return strings.HasSuffix(p, "K-Vision.app/Contents/MacOS/kv")
		}
		return filepath.Base(p) == want && strings.Count(strings.Trim(p, "/"), "/") <= 1
	}
	out := filepath.Join(work, "new-"+want)
	write := func(r io.Reader) error {
		f, err := os.OpenFile(out, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, io.LimitReader(r, maxAsset)); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	}
	if strings.HasSuffix(archive, ".zip") {
		z, err := zip.OpenReader(archive)
		if err != nil {
			return "", err
		}
		defer z.Close()
		for _, f := range z.File {
			if f.FileInfo().Mode().IsRegular() && match(f.Name) {
				r, err := f.Open()
				if err != nil {
					return "", err
				}
				err = write(r)
				r.Close()
				return out, err
			}
		}
		return "", fmt.Errorf("the download has no %s in it", want)
	}
	f, err := os.Open(archive)
	if err != nil {
		return "", err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return "", fmt.Errorf("the download has no %s in it", want)
		}
		if err != nil {
			return "", err
		}
		if h.Typeflag == tar.TypeReg && match(h.Name) {
			return out, write(tr)
		}
	}
}

// checkVersion runs the new kv once: it must start on this machine and be the
// version we meant to install.
func checkVersion(ctx context.Context, kv, want string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, kv, "--version").Output()
	if err != nil {
		return fmt.Errorf("the new kv does not start on this machine (%v); nothing was changed", err)
	}
	got := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(b)), "k-vision"))
	if got != want {
		return fmt.Errorf("the new kv says it is %q, expected %s; nothing was changed", got, want)
	}
	return nil
}

// swap puts staged in place of old. The old copy is moved aside first (a running
// binary can be renamed on every OS, not always overwritten) and restored if the new
// one can't be moved in.
func swap(old, staged, work string) error {
	aside := filepath.Join(work, "previous-"+filepath.Base(old))
	if err := os.Rename(old, aside); err != nil {
		return fmt.Errorf("could not move the old copy aside: %w", err)
	}
	if err := os.Rename(staged, old); err != nil {
		if back := os.Rename(aside, old); back != nil {
			return fmt.Errorf("could not put the new copy in place (%v) nor restore the old one (%v); reinstall with install.sh", err, back)
		}
		return fmt.Errorf("could not put the new copy in place: %w (the old copy is back)", err)
	}
	if goos == "windows" {
		// The running kv.exe can't be deleted until it exits; leave it next to the new
		// one (removed by the next update) instead of failing the whole update.
		if err := os.Rename(aside, old+".old"); err == nil {
			return nil
		}
	}
	return nil // work, holding the old copy, is removed by the caller
}

// Restart starts the newly installed kv as `kv restart`, detached, so it can stop
// this process and open the new version.
func Restart(kv string) error {
	cmd := exec.Command(kv, "restart")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
	detach(cmd)
	return cmd.Start()
}

// CleanupOld removes a kv.exe.old left by an update on Windows.
func CleanupOld() {
	if goos != "windows" {
		return
	}
	if exe, err := executable(); err == nil {
		_ = os.Remove(exe + ".old")
	}
}

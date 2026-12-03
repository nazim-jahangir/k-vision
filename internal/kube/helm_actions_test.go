package kube

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	kubefake "k8s.io/client-go/kubernetes/fake"
)

// fakeHelm installs a stand-in helm (KV_HELM) that records every call, one line of
// arguments per call, and answers `repo list` / `search repo` with canned JSON.
// Nothing real is run; the audit log goes to a temp file.
func fakeHelm(t *testing.T) (calls func() []string, audit func() []Audit) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "` + log + `"
for a in "$@"; do if [ -f "$a" ] && grep -q fail-me "$a"; then echo "Error: UPGRADE FAILED: boom" >&2; exit 1; fi; done
case "$*" in
  *"repo list"*) echo '[{"name":"acme","url":"https://charts.example"},{"name":"other","url":"https://o.example"}]';;
  *"search repo"*) echo '[{"name":"acme/web","version":"1.2.0","app_version":"1.2"},{"name":"acme/web","version":"1.1.0","app_version":"1.1"},{"name":"acme/web-ui","version":"9.0.0"},{"name":"other/web","version":"1.2.0"}]';;
  *"--dry-run=server"*) echo "NAME: web"; echo "MANIFEST: lots";;
  *) echo "Release \"web\" has been upgraded. Happy Helming!"; echo "NAME: web"; echo "LAST DEPLOYED: now"; echo "STATUS: deployed";;
esac
`
	bin := filepath.Join(dir, "helm")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KV_HELM", bin)
	auditFile := filepath.Join(dir, "audit.log")
	t.Setenv("KV_AUDIT_LOG", auditFile)
	calls = func() []string {
		b, _ := os.ReadFile(log)
		s := strings.TrimSpace(string(b))
		if s == "" {
			return nil
		}
		return strings.Split(s, "\n")
	}
	audit = func() []Audit {
		f, err := os.Open(auditFile)
		if err != nil {
			return nil
		}
		defer f.Close()
		var out []Audit
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			var a Audit
			_ = json.Unmarshal(sc.Bytes(), &a)
			out = append(out, a)
		}
		return out
	}
	return calls, audit
}

func helmTestCluster(t *testing.T) *Cluster {
	cs := kubefake.NewSimpleClientset(
		helmSecret(t, "apps", "web", 1, "superseded", "1.0.0", nil),
		helmSecret(t, "apps", "web", 2, "deployed", "1.1.0", map[string]any{"image": map[string]any{"tag": "b"}}),
	)
	return &Cluster{Context: "kind-test", Typed: cs}
}

func TestHelmRollbackAndUninstall(t *testing.T) {
	calls, audit := fakeHelm(t)
	c := helmTestCluster(t)
	ctx := context.Background()
	if err := c.HelmRollback(ctx, "apps", "web", 1); err != nil {
		t.Fatal(err)
	}
	if err := c.HelmUninstall(ctx, "apps", "web"); err != nil {
		t.Fatal(err)
	}
	got := calls()
	want := []string{
		"--kube-context kind-test rollback web 1 --namespace apps",
		"--kube-context kind-test uninstall web --namespace apps",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("helm calls:\n got %q\nwant %q", got, want)
	}
	a := audit()
	if len(a) != 2 || a[0].Action != "helm-rollback" || a[0].Detail != "to revision 1" || a[1].Action != "helm-uninstall" ||
		a[0].Kind != "helm-release" || a[0].Namespace != "apps" || a[0].Name != "web" || a[0].Context != "kind-test" {
		t.Fatalf("audit: %+v", a)
	}
}

// Names that would read as flags, or are not names at all, never reach helm.
func TestHelmRefusesBadInput(t *testing.T) {
	calls, _ := fakeHelm(t)
	c := helmTestCluster(t)
	ctx := context.Background()
	for _, name := range []string{"--post-renderer=/bin/sh", "-x", "Web", "a b", ""} {
		if err := c.HelmUninstall(ctx, "apps", name); err == nil {
			t.Errorf("uninstall accepted name %q", name)
		}
	}
	if err := c.HelmRollback(ctx, "--all-namespaces", "web", 1); err == nil {
		t.Error("rollback accepted a flag as namespace")
	}
	if err := c.HelmRollback(ctx, "apps", "web", 0); err == nil {
		t.Error("rollback accepted revision 0")
	}
	for _, bad := range []struct{ chart, ver string }{
		{"--repo=https://evil/web", "1.2.0"}, // flag as chart
		{"acme/web", "--set=x"},              // flag as version
		{"./web", "1.2.0"},                   // local path, not repo/chart
		{"acme/other-chart", "1.2.0"},        // a different chart than the release's
	} {
		if _, err := c.HelmUpgrade(ctx, "apps", "web", bad.chart, bad.ver, "", false); err == nil {
			t.Errorf("upgrade accepted %s %s", bad.chart, bad.ver)
		}
	}
	if _, err := c.HelmUpgrade(ctx, "apps", "web", "acme/web", "1.2.0", "a: [unclosed", false); err == nil ||
		!strings.Contains(err.Error(), "YAML") {
		t.Errorf("upgrade accepted broken YAML: %v", err)
	}
	if got := calls(); len(got) != 0 {
		t.Fatalf("helm was called for bad input: %q", got)
	}
}

func TestHelmUpgrade(t *testing.T) {
	calls, audit := fakeHelm(t)
	c := helmTestCluster(t)
	ctx := context.Background()
	before := len(tempValuesFiles())

	msg, err := c.HelmUpgrade(ctx, "apps", "web", "acme/web", "1.2.0", "image:\n  tag: c\n", true)
	if err != nil || !strings.HasPrefix(msg, "Dry run passed") {
		t.Fatalf("dry run: %q %v", msg, err)
	}
	msg, err = c.HelmUpgrade(ctx, "apps", "web", "acme/web", "1.2.0", "image:\n  tag: c\n", false)
	if err != nil || !strings.Contains(msg, "has been upgraded") {
		t.Fatalf("upgrade: %q %v", msg, err)
	}
	var got []string // the helm runs that touch the cluster; `search repo` reads the local index
	for _, l := range calls() {
		if !strings.HasPrefix(l, "search repo") {
			got = append(got, l)
		}
	}
	if len(got) != 2 || !strings.HasSuffix(got[0], "--dry-run=server") || strings.Contains(got[1], "dry-run") ||
		!strings.HasPrefix(got[1], "--kube-context kind-test upgrade web acme/web --version 1.2.0 --namespace apps --values ") {
		t.Fatalf("helm calls: %q", got)
	}
	// Only the real upgrade is a write; the dry run is not audited.
	if a := audit(); len(a) != 1 || a[0].Action != "helm-upgrade" || a[0].Detail != "acme/web 1.2.0" {
		t.Fatalf("audit: %+v", a)
	}
	if n := len(tempValuesFiles()); n != before {
		t.Fatalf("values file left behind (%d before, %d after)", before, n)
	}
}

func TestHelmErrorsComeThrough(t *testing.T) {
	_, audit := fakeHelm(t)
	c := helmTestCluster(t)
	_, err := c.HelmUpgrade(context.Background(), "apps", "web", "acme/web", "1.2.0", "fail-me: true\n", false)
	if err == nil || err.Error() != "UPGRADE FAILED: boom" {
		t.Fatalf("error: %v", err)
	}
	if a := audit(); len(a) != 1 || a[0].Error != "UPGRADE FAILED: boom" {
		t.Fatalf("failed upgrade not audited with its error: %+v", a)
	}
}

func TestHelmUpgradeInfo(t *testing.T) {
	_, _ = fakeHelm(t)
	c := helmTestCluster(t)
	info, err := c.HelmUpgradeInfo(context.Background(), "apps", "web", false)
	if err != nil {
		t.Fatal(err)
	}
	if info.Chart != "web" || info.ChartVersion != "1.1.0" || !strings.Contains(info.Values, "tag: b") || info.Repos != 2 {
		t.Fatalf("info: %+v", info)
	}
	// web-ui is a different chart. other/web has the same name but not the release's
	// current version 1.1.0, so it is not where the release came from: only acme is offered.
	var got []string
	for _, v := range info.Versions {
		got = append(got, v.Chart+"@"+v.Version)
	}
	if strings.Join(got, " ") != "acme/web@1.2.0 acme/web@1.1.0" || info.Note != "" {
		t.Fatalf("versions: %v note %q", got, info.Note)
	}
	// The server holds to the same list, whatever the page sends.
	for _, bad := range [][2]string{{"other/web", "1.2.0"}, {"acme/web", "9.9.9"}} {
		if _, err := c.HelmUpgrade(context.Background(), "apps", "web", bad[0], bad[1], "", true); err == nil ||
			!strings.Contains(err.Error(), "not among the versions offered") {
			t.Errorf("upgrade to %s %s: %v", bad[0], bad[1], err)
		}
	}
}

func TestHelmMissingBinary(t *testing.T) {
	t.Setenv("KV_HELM", "")
	t.Setenv("PATH", t.TempDir())
	if _, err := HelmBinary(); err == nil {
		// Fine on machines without helm in /opt/homebrew or /usr/local; only check the message otherwise.
		t.Skip("helm found in a standard location")
	}
	c := helmTestCluster(t)
	info, err := c.HelmUpgradeInfo(context.Background(), "apps", "web", false)
	if err != nil || !strings.Contains(info.Note, "helm command was not found") {
		t.Fatalf("missing helm should be a note, got %+v %v", info, err)
	}
	if err := c.HelmUninstall(context.Background(), "apps", "web"); err == nil {
		t.Fatal("uninstall without helm succeeded")
	}
}

// A release whose version no repo carries came from a repo we do not know: nothing is
// offered (other/web is a same-named chart, maybe not this one), and the server refuses.
func TestHelmUpgradeUnknownRepo(t *testing.T) {
	_, _ = fakeHelm(t)
	c := &Cluster{Context: "kind-test", Typed: kubefake.NewSimpleClientset(helmSecret(t, "apps", "web", 1, "deployed", "0.5.0", nil))}
	info, err := c.HelmUpgradeInfo(context.Background(), "apps", "web", false)
	if err != nil || len(info.Versions) != 0 || !strings.Contains(info.Note, "not clear which repo") {
		t.Fatalf("info: %+v %v", info, err)
	}
	if _, err := c.HelmUpgrade(context.Background(), "apps", "web", "acme/web", "1.2.0", "", true); err == nil {
		t.Fatal("upgrade from an unknown repo was accepted")
	}
}

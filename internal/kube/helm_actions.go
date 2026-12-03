package kube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

// Reading releases needs no helm binary (helm.go decodes the release Secrets). Changing
// them does: a rollback, upgrade or uninstall runs hooks, does a three-way merge against
// the live objects and keeps the revision history consistent -- that is Helm itself, and
// re-implementing it would be the riskiest code in the tool. So the writes call the helm
// CLI, as other Kubernetes desktop clients do. The Helm Go SDK would pull in an older client-go (see the handbook's traps).
//
// helm reads the kubeconfig the same way we do ($KUBECONFIG, else ~/.kube/config), so
// --kube-context names exactly the cluster the user is looking at.

// HelmVersionChoice is a chart version that an upgrade can move to.
type HelmVersionChoice struct {
	Chart      string `json:"chart"` // repo/name, as `helm upgrade` takes it
	Version    string `json:"version"`
	AppVersion string `json:"appVersion,omitempty"`
}

// HelmUpgradeInfo is what the upgrade tab shows: the current chart and values, and the
// versions of the same chart in the user's local helm repos.
type HelmUpgradeInfo struct {
	Chart        string              `json:"chart"`
	ChartVersion string              `json:"chartVersion"`
	Values       string              `json:"values"`
	Versions     []HelmVersionChoice `json:"versions"`
	Repos        int                 `json:"repos"`          // how many helm repos are configured
	Note         string              `json:"note,omitempty"` // why there is nothing to pick, if so
}

// HelmBinary finds helm: KV_HELM, then PATH, then the usual install places (the app's
// launcher loads the login shell's PATH, but a Finder launch can still miss Homebrew's).
func HelmBinary() (string, error) {
	if p := os.Getenv("KV_HELM"); p != "" {
		return p, nil
	}
	if p, err := exec.LookPath("helm"); err == nil {
		return p, nil
	}
	for _, p := range []string{"/opt/homebrew/bin/helm", "/usr/local/bin/helm", "/usr/bin/helm"} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", errors.New("the helm command was not found: install Helm 3 (brew install helm) or set KV_HELM to its path")
}

// Release and namespace names are DNS labels; chart refs and versions are checked too.
// None of them may start with "-": exec does not use a shell, but helm would still read
// such a value as a flag.
var (
	helmNameRe    = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
	helmChartRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)
	helmVersionRe = regexp.MustCompile(`^v?[0-9A-Za-z][0-9A-Za-z.+_-]*$`)
)

func checkHelmTarget(namespace, name string) error {
	if !helmNameRe.MatchString(name) {
		return fmt.Errorf("%q is not a valid release name", name)
	}
	if !helmNameRe.MatchString(namespace) {
		return fmt.Errorf("%q is not a valid namespace", namespace)
	}
	return nil
}

// helmRun runs helm against this cluster and returns its output (stdout, else stderr).
func (c *Cluster) helmRun(ctx context.Context, args ...string) (string, error) {
	bin, err := HelmBinary()
	if err != nil {
		return "", err
	}
	if c.Context != "" {
		args = append([]string{"--kube-context", c.Context}, args...)
	}
	return runHelm(ctx, bin, args...)
}

func runHelm(ctx context.Context, bin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		msg = strings.TrimPrefix(msg, "Error: ")
		if ctx.Err() != nil {
			msg = strings.TrimSuffix("helm did not finish in time: "+msg, ": ")
		}
		if msg == "" {
			msg = err.Error()
		}
		return "", errors.New(cut(msg, 4000))
	}
	return strings.TrimSpace(out.String()), nil
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// HelmRollback rolls a release back to an earlier revision; Helm records it as a new
// revision, so it can itself be rolled back.
func (c *Cluster) HelmRollback(ctx context.Context, namespace, name string, revision int) (err error) {
	a := Audit{Context: c.Context, Action: "helm-rollback", Kind: "helm-release", Namespace: namespace, Name: name,
		Detail: "to revision " + strconv.Itoa(revision)}
	defer func() { record(a, err) }()
	if err = checkHelmTarget(namespace, name); err != nil {
		return err
	}
	if revision < 1 {
		return errors.New("pick the revision to roll back to")
	}
	_, err = c.helmRun(ctx, "rollback", name, strconv.Itoa(revision), "--namespace", namespace)
	return err
}

// HelmUninstall deletes a release and the objects it created (helm uninstall).
func (c *Cluster) HelmUninstall(ctx context.Context, namespace, name string) (err error) {
	a := Audit{Context: c.Context, Action: "helm-uninstall", Kind: "helm-release", Namespace: namespace, Name: name}
	defer func() { record(a, err) }()
	if err = checkHelmTarget(namespace, name); err != nil {
		return err
	}
	_, err = c.helmRun(ctx, "uninstall", name, "--namespace", namespace)
	return err
}

// HelmUpgrade upgrades a release to chartRef@version with the given values (the full
// user-supplied values, as the upgrade tab shows them -- like `helm upgrade -f`, not
// --reuse-values). dryRun asks the API server to validate without changing anything.
// Only the release's own chart is accepted: an upgrade that swaps the chart is a
// different kind of change than this tab is for.
func (c *Cluster) HelmUpgrade(ctx context.Context, namespace, name, chartRef, version, values string, dryRun bool) (out string, err error) {
	if !dryRun {
		a := Audit{Context: c.Context, Action: "helm-upgrade", Kind: "helm-release", Namespace: namespace, Name: name,
			Detail: chartRef + " " + version}
		defer func() { record(a, err) }()
	}
	if err = checkHelmTarget(namespace, name); err != nil {
		return "", err
	}
	if !helmChartRe.MatchString(chartRef) {
		return "", fmt.Errorf("%q is not a chart from a helm repo (repo/chart)", chartRef)
	}
	if !helmVersionRe.MatchString(version) {
		return "", fmt.Errorf("%q is not a chart version", version)
	}
	if values = strings.TrimSpace(values); values != "" {
		var probe map[string]any
		if err = yaml.Unmarshal([]byte(values), &probe); err != nil {
			return "", fmt.Errorf("the values are not valid YAML: %w", err)
		}
	}
	cur, err := c.HelmRelease(ctx, namespace, name, 0)
	if err != nil {
		return "", err
	}
	if chartName(chartRef) != cur.Chart {
		return "", fmt.Errorf("%s is not the chart of this release (%s)", chartRef, cur.Chart)
	}
	// Two repos can carry different charts under the same name (bitnami/external-dns is
	// not kubernetes-sigs' external-dns). Only what the upgrade tab offers is accepted.
	choices, _, err := c.helmChoices(ctx, cur.Chart, cur.ChartVersion)
	if err != nil {
		return "", err
	}
	known := false
	for _, v := range choices {
		known = known || (v.Chart == chartRef && v.Version == version)
	}
	if !known {
		return "", fmt.Errorf("%s %s is not among the versions offered for this release (from the repo that has its current version %s)", chartRef, version, cur.ChartVersion)
	}
	f, err := os.CreateTemp("", "kv-helm-values-*.yaml")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	if _, err = f.WriteString(values + "\n"); err == nil {
		err = f.Close()
	}
	if err != nil {
		return "", err
	}
	args := []string{"upgrade", name, chartRef, "--version", version, "--namespace", namespace, "--values", f.Name()}
	if dryRun {
		args = append(args, "--dry-run=server")
	}
	out, err = c.helmRun(ctx, args...)
	if err != nil {
		return "", err
	}
	if dryRun {
		// The dry run prints the whole rendered manifest; the tab only needs the verdict.
		return fmt.Sprintf("Dry run passed: the API server accepts %s %s with these values. Nothing was changed.", chartRef, version), nil
	}
	return firstLines(out, 3), nil
}

func chartName(ref string) string { return ref[strings.LastIndex(ref, "/")+1:] }

func firstLines(s string, n int) string {
	lines := strings.SplitN(s, "\n", n+1)
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}

// HelmUpgradeInfo lists the versions of this release's chart in the local helm repos
// (helm search repo, which reads the repo index cached on this machine). refresh runs
// `helm repo update` first; that only touches the local cache, never the cluster.
func (c *Cluster) HelmUpgradeInfo(ctx context.Context, namespace, name string, refresh bool) (*HelmUpgradeInfo, error) {
	if err := checkHelmTarget(namespace, name); err != nil {
		return nil, err
	}
	cur, err := c.HelmRelease(ctx, namespace, name, 0)
	if err != nil {
		return nil, err
	}
	info := &HelmUpgradeInfo{Chart: cur.Chart, ChartVersion: cur.ChartVersion, Values: cur.Values, Versions: []HelmVersionChoice{}}
	bin, err := HelmBinary()
	if err != nil {
		info.Note = err.Error()
		return info, nil
	}
	repoOut, err := runHelm(ctx, bin, "repo", "list", "--output", "json")
	var repos []struct{ Name string }
	if err == nil {
		_ = json.Unmarshal([]byte(repoOut), &repos)
	}
	info.Repos = len(repos)
	if len(repos) == 0 {
		info.Note = "No helm repos are configured on this machine. Add the chart's repo (helm repo add <name> <url>), then refresh."
		return info, nil
	}
	if refresh {
		uctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		_, uerr := runHelm(uctx, bin, "repo", "update")
		cancel()
		if uerr != nil {
			info.Note = "helm repo update: " + uerr.Error()
		}
	}
	versions, matched, err := c.helmChoices(ctx, cur.Chart, cur.ChartVersion)
	if err != nil {
		info.Note = err.Error()
		return info, nil
	}
	info.Versions = versions
	if !matched && info.Note == "" {
		info.Note = fmt.Sprintf("None of your %d helm repos has %s %s, the version this release runs, so it is not clear which repo it came from (repos can carry different charts with the same name). Add the repo it was installed from (helm repo add …) and refresh. Charts from an OCI registry or a local folder cannot be upgraded from here.", len(repos), cur.Chart, cur.ChartVersion)
	}
	return info, nil
}

// maxVersions caps the list: argo-cd alone has over a thousand versions.
const maxVersions = 200

// helmChoices is what an upgrade may move to: versions of the chart named like the
// release's, from the repos that carry the release's current version -- that is how we
// tell which repo it came from. If no repo has it, nothing is offered (matched is false):
// a same-named chart from another repo is a different chart, and guessing on a
// production release is worse than asking for the right repo.
func (c *Cluster) helmChoices(ctx context.Context, chart, current string) (out []HelmVersionChoice, matched bool, err error) {
	bin, err := HelmBinary()
	if err != nil {
		return nil, false, err
	}
	// A plain search word matches substrings; the exact chart name is checked in pickVersions.
	res, err := runHelm(ctx, bin, "search", "repo", chart, "--versions", "--output", "json")
	if err != nil {
		return nil, false, errors.New("helm search repo: " + err.Error())
	}
	all := pickVersions(res, chart)
	home := map[string]bool{}
	for _, v := range all {
		if v.Version == current {
			home[v.Chart] = true
		}
	}
	out = []HelmVersionChoice{}
	for _, v := range all {
		if home[v.Chart] {
			out = append(out, v)
		}
	}
	if len(out) > maxVersions {
		// Keep the newest, and the current version (to change only the values) even if it is older.
		var cur []HelmVersionChoice
		for _, v := range out[maxVersions:] {
			if v.Version == current {
				cur = append(cur, v)
			}
		}
		out = append(out[:maxVersions:maxVersions], cur...)
	}
	return out, len(home) > 0, nil
}

// pickVersions keeps the search results whose chart name is exactly the release's
// chart, newest first as helm prints them.
func pickVersions(searchJSON, chart string) []HelmVersionChoice {
	var hits []struct {
		Name       string `json:"name"`
		Version    string `json:"version"`
		AppVersion string `json:"app_version"`
	}
	if json.Unmarshal([]byte(searchJSON), &hits) != nil {
		return []HelmVersionChoice{}
	}
	out := []HelmVersionChoice{}
	seen := map[string]bool{}
	for _, h := range hits {
		if chartName(h.Name) != chart || !helmChartRe.MatchString(h.Name) || seen[h.Name+" "+h.Version] {
			continue
		}
		seen[h.Name+" "+h.Version] = true
		out = append(out, HelmVersionChoice{Chart: h.Name, Version: h.Version, AppVersion: h.AppVersion})
	}
	// Keep helm's order (newest first within a repo), but group by repo name so two
	// repos carrying the same chart do not interleave.
	sort.SliceStable(out, func(i, j int) bool { return out[i].Chart < out[j].Chart })
	return out
}

// tempValuesFiles is for tests: an upgrade must not leave its values file behind.
func tempValuesFiles() []string {
	m, _ := filepath.Glob(filepath.Join(os.TempDir(), "kv-helm-values-*.yaml"))
	return m
}

// Package update checks for and installs newer releases. Requests go out
// anonymously and fall back to the GitHub CLI, and the new binary is renamed into
// place, never written over. See ADR-0004.
package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Repo is the source of releases.
const Repo = "aleck31/agent-session-butler"

// Release is the part of a GitHub release this package needs.
type Release struct {
	Tag string // e.g. "v0.7.4"
	URL string // the release page, for pointing a user at the notes
}

// Version is a parsed X.Y.Z. Anything else fails to parse rather than being
// guessed at, so a malformed tag can never look like an upgrade.
type Version [3]int

func ParseVersion(s string) (Version, error) {
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(s), "v"), ".")
	if len(parts) != 3 {
		return Version{}, fmt.Errorf("not X.Y.Z: %q", s)
	}
	var v Version
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return Version{}, fmt.Errorf("not X.Y.Z: %q", s)
		}
		v[i] = n
	}
	return v, nil
}

func (v Version) String() string { return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]) }

// Newer reports whether v is strictly newer than other.
func (v Version) Newer(other Version) bool {
	for i := range v {
		if v[i] != other[i] {
			return v[i] > other[i]
		}
	}
	return false
}

// LatestRelease resolves the newest release anonymously, falling back to gh, whose
// credentials get past a shared IP's anonymous rate limit or a private repo.
func LatestRelease(ctx context.Context) (Release, error) {
	tag, err := latestViaAPI(ctx)
	if err != nil {
		ghTag, ghErr := latestViaGH(ctx)
		if ghErr != nil || ghTag == "" {
			return Release{}, err
		}
		tag = ghTag
	}
	return Release{Tag: tag, URL: releaseURL(tag)}, nil
}

func releaseURL(tag string) string {
	return "https://github.com/" + Repo + "/releases/tag/" + tag
}

func latestViaGH(ctx context.Context) (string, error) {
	if _, err := exec.LookPath("gh"); err != nil {
		return "", err
	}
	out, err := exec.CommandContext(ctx, "gh", "release", "view",
		"--repo", Repo, "--json", "tagName", "--jq", ".tagName").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func latestViaAPI(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"https://api.github.com/repos/"+Repo+"/releases/latest", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// 404 here is usually a private repo answering an anonymous request.
		return "", fmt.Errorf("github returned %s", resp.Status)
	}
	var body struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return "", err
	}
	if body.TagName == "" {
		return "", errors.New("release has no tag_name")
	}
	return body.TagName, nil
}

// AssetName is the release asset for this machine, matching what the release
// workflow produces and install.sh looks for.
func AssetName(tag string) (string, error) {
	var goos, arch string
	switch runtime.GOOS {
	case "linux", "darwin", "windows":
		goos = runtime.GOOS
	default:
		return "", fmt.Errorf("unsupported OS %q", runtime.GOOS)
	}
	switch runtime.GOARCH {
	case "amd64", "arm64":
		arch = runtime.GOARCH
	default:
		return "", fmt.Errorf("unsupported architecture %q", runtime.GOARCH)
	}
	ext := ""
	if goos == "windows" {
		ext = ".exe"
	}
	return fmt.Sprintf("asbutler-%s-%s-%s%s", tag, goos, arch, ext), nil
}

// Apply downloads this machine's asset for tag and replaces the running
// executable with it, returning the path that was replaced.
func Apply(ctx context.Context, tag string) (string, error) {
	asset, err := AssetName(tag)
	if err != nil {
		return "", err
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	// Resolve symlinks so a linked install is replaced at its real location.
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}

	// Staged in the target's directory because the final rename must stay within
	// one filesystem to be atomic.
	stage := filepath.Join(filepath.Dir(exe), ".asbutler-update-"+strconv.Itoa(os.Getpid()))
	defer os.Remove(stage) // a no-op once the rename has consumed it

	if err := download(ctx, tag, asset, stage); err != nil {
		return "", err
	}
	if err := verifyBinary(stage, tag); err != nil {
		return "", err
	}
	mode := os.FileMode(0o755)
	if info, err := os.Stat(exe); err == nil {
		mode = info.Mode().Perm()
	}
	if err := os.Chmod(stage, mode); err != nil {
		return "", err
	}
	// Rename, never write in place: macOS caches a code signature per inode and
	// SIGKILLs a binary whose bytes changed underneath it (ADR-0004).
	if err := replaceExe(stage, exe); err != nil {
		return "", fmt.Errorf("could not replace %s: %w", exe, err)
	}
	return exe, nil
}

// replaceExe renames stage over exe. Windows refuses to replace a running .exe but
// lets it be renamed, so there the old one moves aside to exe+".old" first, and the
// next update removes it.
func replaceExe(stage, exe string) error {
	if runtime.GOOS != "windows" {
		return os.Rename(stage, exe)
	}
	old := exe + ".old"
	_ = os.Remove(old)
	if err := os.Rename(exe, old); err != nil {
		return err
	}
	if err := os.Rename(stage, exe); err != nil {
		_ = os.Rename(old, exe) // put the working binary back
		return err
	}
	return nil
}

// download fetches the asset anonymously, falling back to gh as LatestRelease does.
func download(ctx context.Context, tag, asset, dest string) error {
	err := downloadHTTP(ctx, tag, asset, dest)
	if err == nil {
		return nil
	}
	if _, lookErr := exec.LookPath("gh"); lookErr != nil {
		return err
	}
	out, ghErr := exec.CommandContext(ctx, "gh", "release", "download", tag,
		"--repo", Repo, "--pattern", asset, "--output", dest, "--clobber").CombinedOutput()
	if ghErr == nil {
		return nil
	}
	// Keep gh's own message: it separates "not logged in" from "no such asset".
	return fmt.Errorf("anonymous download: %w; gh: %s", err, lastLine(strings.TrimSpace(string(out))))
}

func downloadHTTP(ctx context.Context, tag, asset, dest string) error {
	url := "https://github.com/" + Repo + "/releases/download/" + tag + "/" + asset
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading %s: %s (a private repo needs `gh auth login`)", asset, resp.Status)
	}
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// verifyBinary runs the download's own `version` before trusting it, so a
// truncated or wrong-platform file fails here instead of replacing a working
// binary with a broken one.
func verifyBinary(path, tag string) error {
	if err := os.Chmod(path, 0o755); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "version")
	// No notice: an old binary's "newer release is available: <tag>" would otherwise pass.
	cmd.Env = append(os.Environ(), "ASBUTLER_NO_UPDATE_CHECK=1")
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("the downloaded binary does not run: %w", err)
	}
	got, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if want := "asbutler v" + strings.TrimPrefix(tag, "v"); strings.TrimSpace(got) != want {
		return fmt.Errorf("the downloaded binary reports %q, expected %q", got, want)
	}
	return nil
}

func lastLine(s string) string {
	if i := strings.LastIndexByte(strings.TrimRight(s, "\n"), '\n'); i >= 0 {
		return strings.TrimSpace(s[i+1:])
	}
	return s
}

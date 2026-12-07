package version

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Canonical release origin. Release builds come only from release.yml on a
// tag that equals main, and they are published as Forgejo Releases here.
const (
	ReleaseOrigin     = "https://git.oklabs.uk"
	ReleaseRepository = "BeFeast/ok-gobot"
)

// ReleaseStatus describes how embedded metadata matches a published Release.
type ReleaseStatus int

const (
	// ReleaseUnknown means the lookup could not answer (network, server error,
	// malformed reply). It claims neither published nor unpublished.
	ReleaseUnknown ReleaseStatus = iota
	// ReleasePublished means a non-draft, non-prerelease Release exists for the
	// embedded version and its tag points at the embedded commit.
	ReleasePublished
	// ReleaseUnpublished means the metadata does not match a published Release.
	ReleaseUnpublished
)

func (s ReleaseStatus) String() string {
	switch s {
	case ReleasePublished:
		return "published"
	case ReleaseUnpublished:
		return "unpublished"
	default:
		return "unknown"
	}
}

// Provenance is the result of a release lookup for one version and commit.
type Provenance struct {
	Status  ReleaseStatus
	Version string
	Commit  string
	Detail  string
}

// ReleaseLookup checks the embedded version and commit against published
// Forgejo Releases.
type ReleaseLookup struct {
	Client     *http.Client
	Origin     string
	Repository string
}

// DefaultReleaseLookup queries the canonical release origin with a bounded
// timeout.
func DefaultReleaseLookup() ReleaseLookup {
	return ReleaseLookup{
		Client:     &http.Client{Timeout: 5 * time.Second},
		Origin:     ReleaseOrigin,
		Repository: ReleaseRepository,
	}
}

var stableTag = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

var errNotFound = errors.New("not found")

const maxLookupBody = 1 << 20

// CheckRunning checks the version and commit embedded in this binary.
func (l ReleaseLookup) CheckRunning(ctx context.Context) Provenance {
	return l.Check(ctx, Version, Commit)
}

// Check reports whether version and commit match a published Release.
func (l ReleaseLookup) Check(ctx context.Context, ver, commit string) Provenance {
	p := Provenance{Version: ver, Commit: commit}
	unpublished := func(format string, args ...any) Provenance {
		p.Status = ReleaseUnpublished
		p.Detail = fmt.Sprintf(format, args...)
		return p
	}
	unknown := func(format string, args ...any) Provenance {
		p.Status = ReleaseUnknown
		p.Detail = fmt.Sprintf(format, args...)
		return p
	}

	if !stableTag.MatchString(ver) {
		return unpublished("embedded version %q is not a stable release tag", ver)
	}
	commit = strings.ToLower(strings.TrimSpace(commit))
	if commit == "" {
		return unpublished("no commit is embedded in this build")
	}
	if len(commit) < 7 || strings.Trim(commit, "0123456789abcdef") != "" {
		return unpublished("embedded commit %q is not a git commit id", p.Commit)
	}

	repo := l.Repository
	if repo == "" {
		repo = ReleaseRepository
	}
	origin := strings.TrimRight(l.Origin, "/")
	if origin == "" {
		origin = ReleaseOrigin
	}
	base := origin + "/api/v1/repos/" + repo

	var release struct {
		TagName    string `json:"tag_name"`
		Draft      *bool  `json:"draft"`
		Prerelease *bool  `json:"prerelease"`
	}
	switch err := l.getJSON(ctx, base+"/releases/tags/"+url.PathEscape(ver), &release); {
	case errors.Is(err, errNotFound):
		return unpublished("%s has no published Release in %s", ver, repo)
	case err != nil:
		return unknown("release lookup unavailable: %v", err)
	}
	if release.TagName != ver {
		return unknown("release lookup returned tag %q for %q", release.TagName, ver)
	}
	if release.Draft == nil || release.Prerelease == nil {
		return unknown("release lookup omitted draft or prerelease status for %s", ver)
	}
	if *release.Draft {
		return unpublished("the %s Release is a draft, not published", ver)
	}
	if *release.Prerelease {
		return unpublished("the %s Release is a prerelease, not a published release", ver)
	}

	var tag struct {
		Name   string `json:"name"`
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	switch err := l.getJSON(ctx, base+"/tags/"+url.PathEscape(ver), &tag); {
	case errors.Is(err, errNotFound):
		return unpublished("the %s Release exists but its tag is missing", ver)
	case err != nil:
		return unknown("tag lookup unavailable: %v", err)
	}
	tagCommit := strings.ToLower(tag.Commit.SHA)
	if tag.Name != ver || len(tagCommit) != 40 || strings.Trim(tagCommit, "0123456789abcdef") != "" {
		return unknown("tag lookup returned malformed data for %s", ver)
	}
	if !strings.HasPrefix(tagCommit, commit) {
		return unpublished("tag %s points at %.12s, which differs from embedded commit %s", ver, tagCommit, commit)
	}

	p.Status = ReleasePublished
	p.Detail = fmt.Sprintf("embedded version %s and commit %s match a published Release of %s", ver, commit, repo)
	return p
}

func (l ReleaseLookup) getJSON(ctx context.Context, endpoint string, into any) error {
	client := l.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			// Keep the reason, not the full URL.
			return uerr.Err
		}
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxLookupBody))
		return errNotFound
	case resp.StatusCode != http.StatusOK:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxLookupBody))
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxLookupBody)).Decode(into); err != nil {
		return fmt.Errorf("malformed reply: %w", err)
	}
	return nil
}

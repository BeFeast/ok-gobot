package version

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testTagCommit = "0123456789abcdef0123456789abcdef01234567"

type fakeForge struct {
	release   string // body for releases/tags/v1.2.3, "" = 404
	tag       string // body for tags/v1.2.3, "" = 404
	status    int    // forced status for every request when non-zero
	requested []string
}

func (f *fakeForge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.requested = append(f.requested, r.URL.Path)
	if f.status != 0 {
		w.WriteHeader(f.status)
		return
	}
	var body string
	switch r.URL.Path {
	case "/api/v1/repos/Owner/repo/releases/tags/v1.2.3":
		body = f.release
	case "/api/v1/repos/Owner/repo/tags/v1.2.3":
		body = f.tag
	}
	if body == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}

func lookupFor(t *testing.T, forge *fakeForge) ReleaseLookup {
	t.Helper()
	srv := httptest.NewServer(forge)
	t.Cleanup(srv.Close)
	return ReleaseLookup{Client: srv.Client(), Origin: srv.URL, Repository: "Owner/repo"}
}

const (
	publishedRelease = `{"tag_name":"v1.2.3","draft":false,"prerelease":false}`
	matchingTag      = `{"name":"v1.2.3","commit":{"sha":"` + testTagCommit + `"}}`
)

func TestReleaseProvenanceScenarios(t *testing.T) {
	cases := []struct {
		name    string
		forge   fakeForge
		version string
		commit  string
		want    ReleaseStatus
		detail  string
	}{
		{"published release build", fakeForge{release: publishedRelease, tag: matchingTag}, "v1.2.3", "0123456789ab", ReleasePublished, "match a published Release"},
		{"full commit id also matches", fakeForge{release: publishedRelease, tag: matchingTag}, "v1.2.3", testTagCommit, ReleasePublished, "published"},
		{"no release for tag", fakeForge{tag: matchingTag}, "v1.2.3", "0123456789ab", ReleaseUnpublished, "has no published Release"},
		{"draft release", fakeForge{release: `{"tag_name":"v1.2.3","draft":true,"prerelease":false}`, tag: matchingTag}, "v1.2.3", "0123456789ab", ReleaseUnpublished, "draft"},
		{"prerelease", fakeForge{release: `{"tag_name":"v1.2.3","draft":false,"prerelease":true}`, tag: matchingTag}, "v1.2.3", "0123456789ab", ReleaseUnpublished, "prerelease"},
		{"hotfix built from another commit", fakeForge{release: publishedRelease, tag: matchingTag}, "v1.2.3", "fedcba987654", ReleaseUnpublished, "embedded commit fedcba987654"},
		{"release without tag", fakeForge{release: publishedRelease}, "v1.2.3", "0123456789ab", ReleaseUnpublished, "tag is missing"},
		{"server error", fakeForge{status: http.StatusBadGateway}, "v1.2.3", "0123456789ab", ReleaseUnknown, "HTTP 502"},
		{"rate limited", fakeForge{status: http.StatusTooManyRequests}, "v1.2.3", "0123456789ab", ReleaseUnknown, "unavailable"},
		{"malformed release reply", fakeForge{release: `{"tag_name":`, tag: matchingTag}, "v1.2.3", "0123456789ab", ReleaseUnknown, "malformed"},
		{"missing draft status", fakeForge{release: `{"tag_name":"v1.2.3","prerelease":false}`, tag: matchingTag}, "v1.2.3", "0123456789ab", ReleaseUnknown, "omitted draft or prerelease status"},
		{"missing prerelease status", fakeForge{release: `{"tag_name":"v1.2.3","draft":false}`, tag: matchingTag}, "v1.2.3", "0123456789ab", ReleaseUnknown, "omitted draft or prerelease status"},
		{"null draft status", fakeForge{release: `{"tag_name":"v1.2.3","draft":null,"prerelease":false}`, tag: matchingTag}, "v1.2.3", "0123456789ab", ReleaseUnknown, "omitted draft or prerelease status"},
		{"null prerelease status", fakeForge{release: `{"tag_name":"v1.2.3","draft":false,"prerelease":null}`, tag: matchingTag}, "v1.2.3", "0123456789ab", ReleaseUnknown, "omitted draft or prerelease status"},
		{"malformed tag reply", fakeForge{release: publishedRelease, tag: `{"name":"v1.2.3","commit":{"sha":"xyz"}}`}, "v1.2.3", "0123456789ab", ReleaseUnknown, "malformed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forge := tc.forge
			p := lookupFor(t, &forge).Check(context.Background(), tc.version, tc.commit)
			if p.Status != tc.want {
				t.Fatalf("status = %s (%s), want %s", p.Status, p.Detail, tc.want)
			}
			if !strings.Contains(p.Detail, tc.detail) {
				t.Fatalf("detail %q does not mention %q", p.Detail, tc.detail)
			}
		})
	}
}

func TestReleaseProvenanceLocalBuildsNeverQueryTheNetwork(t *testing.T) {
	cases := []struct{ version, commit string }{
		{"dev", ""},
		{"dev", "0123456789ab"},
		{"v1.2.3-4-g0123456", "0123456"},    // make build after a tag
		{"v1.2.3-dirty", "0123456789ab"},    // uncommitted changes
		{"v0.12.4-hotfix4", "0123456789ab"}, // the #55 hotfix naming
		{"v1.2.3", ""},                      // no embedded commit
		{"v1.2.3", "not-a-commit"},
	}
	for _, tc := range cases {
		forge := &fakeForge{release: publishedRelease, tag: matchingTag}
		p := lookupFor(t, forge).Check(context.Background(), tc.version, tc.commit)
		if p.Status != ReleaseUnpublished {
			t.Errorf("%q/%q: status = %s, want unpublished", tc.version, tc.commit, p.Status)
		}
		if len(forge.requested) != 0 {
			t.Errorf("%q/%q: queried %v", tc.version, tc.commit, forge.requested)
		}
	}
}

func TestReleaseProvenanceUnreachableOriginIsUnknown(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	origin := srv.URL
	srv.Close()
	p := ReleaseLookup{Client: srv.Client(), Origin: origin, Repository: "Owner/repo"}.
		Check(context.Background(), "v1.2.3", "0123456789ab")
	if p.Status != ReleaseUnknown {
		t.Fatalf("status = %s (%s), want unknown", p.Status, p.Detail)
	}
	if strings.Contains(p.Detail, origin) {
		t.Fatalf("detail leaks the lookup URL: %q", p.Detail)
	}
}

func TestReleaseProvenanceCancelledContextIsUnknown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := lookupFor(t, &fakeForge{release: publishedRelease, tag: matchingTag}).Check(ctx, "v1.2.3", "0123456789ab")
	if p.Status != ReleaseUnknown {
		t.Fatalf("status = %s, want unknown", p.Status)
	}
}

func TestVersionStringUnchanged(t *testing.T) {
	oldVersion, oldCommit := Version, Commit
	t.Cleanup(func() { Version, Commit = oldVersion, oldCommit })
	Version, Commit = "v1.2.3", "0123456789ab"
	if got := String(); got != "v1.2.3 (0123456789ab)" {
		t.Fatalf("String() = %q", got)
	}
	Version, Commit = "dev", ""
	if got := String(); got != "dev" {
		t.Fatalf("String() = %q", got)
	}
}

func TestDefaultReleaseLookupTargetsCanonicalRepository(t *testing.T) {
	l := DefaultReleaseLookup()
	if l.Origin != ReleaseOrigin || l.Repository != "BeFeast/ok-gobot" {
		t.Fatalf("default lookup = %s %s", l.Origin, l.Repository)
	}
	if l.Client == nil || l.Client.Timeout <= 0 {
		t.Fatal("default lookup must bound its HTTP calls")
	}
}

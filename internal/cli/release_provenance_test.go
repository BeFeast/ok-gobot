package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"ok-gobot/internal/version"
)

func stubReleaseProvenance(t *testing.T, p version.Provenance) *int {
	t.Helper()
	calls := 0
	old := releaseProvenance
	releaseProvenance = func(context.Context) version.Provenance {
		calls++
		return p
	}
	t.Cleanup(func() { releaseProvenance = old })
	return &calls
}

func runVersion(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newVersionCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(context.Background())
	return out.String(), err
}

func TestVersionWithoutFlagPrintsOneLineAndSkipsLookup(t *testing.T) {
	calls := stubReleaseProvenance(t, version.Provenance{Status: version.ReleasePublished})
	out, err := runVersion(t)
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if out != "ok-gobot "+version.String()+"\n" {
		t.Fatalf("version output changed: %q", out)
	}
	if *calls != 0 {
		t.Fatalf("plain version made %d release lookups", *calls)
	}
}

func TestVersionCheckRelease(t *testing.T) {
	cases := []struct {
		status  version.ReleaseStatus
		wantErr string
		line    string
	}{
		{version.ReleasePublished, "", "release: published: "},
		{version.ReleaseUnpublished, "not in any published release", "release: unpublished: "},
		{version.ReleaseUnknown, "lookup unavailable", "release: unknown: "},
	}
	for _, tc := range cases {
		t.Run(tc.status.String(), func(t *testing.T) {
			stubReleaseProvenance(t, version.Provenance{Status: tc.status, Detail: "detail"})
			out, err := runVersion(t, "--check-release")
			if tc.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
			if !strings.HasPrefix(out, "ok-gobot "+version.String()+"\n") {
				t.Fatalf("first line changed: %q", out)
			}
			if !strings.Contains(out, tc.line+"detail") {
				t.Fatalf("output %q lacks %q", out, tc.line)
			}
		})
	}
}

func TestDoctorReleaseProvenanceNeverFailsDoctor(t *testing.T) {
	cases := []struct {
		status  version.ReleaseStatus
		passed  bool
		warning bool
		prefix  string
	}{
		{version.ReleasePublished, true, false, "detail"},
		{version.ReleaseUnpublished, false, true, "NOT a published release: detail"},
		{version.ReleaseUnknown, false, true, "Not verified: detail"},
	}
	for _, tc := range cases {
		result := checkReleaseProvenance(context.Background(), func(context.Context) version.Provenance {
			return version.Provenance{Status: tc.status, Detail: "detail"}
		})
		if result.name != "Release provenance" {
			t.Fatalf("check name = %q", result.name)
		}
		if result.required {
			t.Fatalf("%s: release provenance must not be a required check", tc.status)
		}
		if result.passed != tc.passed || result.warning != tc.warning || result.message != tc.prefix {
			t.Fatalf("%s: got %+v", tc.status, result)
		}
	}
}

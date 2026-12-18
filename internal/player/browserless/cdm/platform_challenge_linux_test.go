//go:build cgo

package cdm

import (
	"os/exec"
	"path/filepath"
	"testing"
)

func TestGenerateChallengeWithUnavailablePlatformAttestation(t *testing.T) {
	for _, version := range []string{"10", "11"} {
		t.Run(version, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "challenge.so")
			cmd := exec.CommandContext(t.Context(), "c++", "-std=c++11", "-shared", "-fPIC", "-I.", "-DTEST_INTERFACE="+version, "testdata/platform_challenge.cpp", "-o", path) //nolint:gosec // Fixed fixture, interface versions and test-owned output path.
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("compile fixture: %v\n%s", err, out)
			}
			engine, err := New(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := engine.Close(); err != nil {
					t.Error(err)
				}
			})
			for _, want := range []string{"A", "B", "C"} {
				message, session, err := engine.GenerateChallenge(make([]byte, 16))
				if err != nil {
					t.Fatal(err)
				}
				if session != want || string(message) != want+" request" {
					t.Fatalf("wrong session or license request for fixture %s", want)
				}
				if want == "A" {
					if err := engine.UpdateSession(session, []byte("fixture license")); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}

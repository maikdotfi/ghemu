// Package ghemutest starts a ghemu emulator for a test.
package ghemutest

import (
	"net/http/httptest"
	"testing"

	"github.com/maikdotfi/ghemu"
)

// New starts an emulator on a local port for the length of the test. Its
// data directory is the test's temporary directory unless opts sets one.
func New(t testing.TB, opts ghemu.Options) *ghemu.Emulator {
	t.Helper()
	if opts.DataDir == "" {
		opts.DataDir = t.TempDir()
	}
	e, err := ghemu.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(e.Handler())
	e.SetURL(srv.URL)
	t.Cleanup(func() {
		srv.Close()
		_ = e.Close()
	})
	return e
}

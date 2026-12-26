package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4nonX/typehaus/internal/protocol"
)

// fakePlatform keeps fonts in a folder without registering them, so the
// tests run on every system and never touch its real fonts.
type fakePlatform struct {
	dir       string
	installed []string
}

func (p *fakePlatform) fontDir() (string, error) { return p.dir, nil }
func (p *fakePlatform) filePrefix() string       { return "" }
func (p *fakePlatform) install(f *Installed) error {
	p.installed = append(p.installed, f.SHA256)
	return nil
}
func (p *fakePlatform) uninstall(f *Installed) error {
	if err := os.Remove(f.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	removeExtras(f)
	return nil
}
func (p *fakePlatform) adopt(*Installed)       {}
func (p *fakePlatform) reload(*Installed) bool { return false }
func (p *fakePlatform) refresh()               {}

// isolate points every folder the agent uses at a temporary one.
func isolate(t *testing.T) (stateFile, fontDir string) {
	t.Helper()
	home := t.TempDir()
	fontDir = filepath.Join(home, "fonts")
	cfg := filepath.Join(home, "cfg")
	for _, d := range []string{fontDir, cfg} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TYPEHAUS_AGENT_HOME", cfg)
	t.Setenv("TYPEHAUS_INVENTORY_DIRS", fontDir) // the scan does see the agent's own files
	for _, v := range []string{"HOME", "XDG_DATA_HOME", "XDG_CONFIG_HOME", "LOCALAPPDATA", "APPDATA", "ProgramData", "CommonProgramFiles"} {
		t.Setenv(v, home)
	}
	forgetSystemFonts()
	t.Cleanup(forgetSystemFonts)
	return filepath.Join(cfg, "state.json"), fontDir
}

func testAgent(t *testing.T, server, fontDir string) (*Agent, *fakePlatform) {
	t.Helper()
	a, err := New(&Config{Server: server, Token: "dev-token", DeviceID: 1, User: "dana"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	p := &fakePlatform{dir: fontDir}
	a.sys = p
	return a, p
}

func write(t *testing.T, p string, b []byte) string {
	t.Helper()
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func shaOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestLoadStateDamaged(t *testing.T) {
	for name, damaged := range map[string][]byte{
		"zero bytes": make([]byte, 84071),
		"empty":      {},
		"cut off":    []byte(`{"etag":"x","fonts":{"ab":{"sha256":"ab"`),
		"wrong type": []byte(`{"etag":"x","fonts":[]}`),
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := isolate(t)
			write(t, p, damaged)
			// the window may read the state before the sync loop does: the
			// recovery mark must survive that
			for range 2 {
				st, err := LoadState()
				if err != nil {
					t.Fatal(err)
				}
				if st.Recovering != p+".damaged" || st.ETag != "" || st.Fonts == nil || len(st.Fonts) != 0 {
					t.Fatalf("state: %+v", st)
				}
			}
			if b, err := os.ReadFile(p + ".damaged"); err != nil || !bytes.Equal(b, damaged) {
				t.Fatalf("damaged file not kept: %d bytes, %v", len(b), err)
			}
			if exists(p + ".tmp") {
				t.Fatal("temporary file left behind")
			}
		})
	}
}

// With a zero-filled state.json, Sync goes on and manages the fonts it
// installed earlier: wanted ones stay (without a download), others go.
func TestSyncReadoptsFonts(t *testing.T) {
	statePath, dir := isolate(t)
	poppins, popSHA := testdataFont(t, "Poppins-Regular.ttf")
	hanken, hanSHA := testdataFont(t, "HankenGrotesk-wght.ttf")
	// the server has no file to download: a reinstall would fail
	ms := &manifestServer{policy: "skip", fonts: []protocol.ManifestFont{
		{ID: 1, SHA256: popSHA, Filename: "Poppins-Regular.ttf", Family: "Poppins", Style: "Regular", FullName: "Poppins Regular", PostScript: "Poppins-Regular", Format: "ttf", LeaseDays: 7},
	}}
	srv := httptest.NewServer(ms.handler())
	defer srv.Close()

	wanted := write(t, filepath.Join(dir, popSHA[:8]+"-Poppins-Regular.ttf"), poppins)
	second := write(t, filepath.Join(dir, popSHA[:8]+"-Poppins-old-name.ttf"), poppins)
	unwanted := write(t, filepath.Join(dir, hanSHA[:8]+"-HankenGrotesk-wght.ttf"), hanken)
	foreign := write(t, filepath.Join(dir, "Someone-elses.ttf"), hanken)
	otherContent := write(t, filepath.Join(dir, "01234567-Hanken.ttf"), hanken)
	write(t, statePath, make([]byte, 84071))

	a, sys := testAgent(t, srv.URL, dir)
	res, err := a.Sync(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Added) != 0 || len(res.Errors) != 0 || len(res.Removed) != 1 {
		t.Fatalf("result: %+v", res)
	}
	st, err := LoadState()
	if err != nil {
		t.Fatal(err)
	}
	f := st.Fonts[popSHA]
	if len(st.Fonts) != 1 || f == nil || f.Adopted || f.FullName != "Poppins Regular" || f.LeaseDays != 7 {
		t.Fatalf("fonts: %+v", f)
	}
	if st.Recovering != "" || st.ETag == "" || len(st.Existing) != 0 {
		t.Fatalf("state: %+v", st)
	}
	if exists(unwanted) {
		t.Fatal("font that is switched off was not removed")
	}
	if exists(wanted) == exists(second) {
		t.Fatal("exactly one copy of the wanted font must remain")
	}
	if !exists(foreign) || !exists(otherContent) {
		t.Fatal("a file the agent can't have installed was removed")
	}
	if len(sys.installed) != 1 {
		t.Fatalf("wanted font not registered again: %v", sys.installed)
	}
	if rep := ms.last(); len(rep.Installed) != 1 || rep.Installed[0] != popSHA || len(rep.Existing) != 0 {
		t.Fatalf("report: %+v", rep)
	}

	// switched off later: removed like any other font
	ms.mu.Lock()
	ms.fonts, ms.policy = nil, "install"
	ms.mu.Unlock()
	if _, err := a.Sync(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if exists(wanted) || exists(second) {
		t.Fatal("re-adopted font not removed after it was switched off")
	}
}

// A damaged font file under the agent's own name is replaced, not taken for
// a font installed outside typehaus.
func TestSyncReplacesDamagedOwnFont(t *testing.T) {
	statePath, dir := isolate(t)
	poppins, popSHA := testdataFont(t, "Poppins-Regular.ttf")
	ms := &manifestServer{policy: "skip", files: map[string][]byte{popSHA: poppins}, fonts: []protocol.ManifestFont{
		{ID: 1, SHA256: popSHA, Filename: "Poppins-Regular.ttf", FullName: "Poppins Regular", PostScript: "Poppins-Regular", Format: "ttf"},
	}}
	srv := httptest.NewServer(ms.handler())
	defer srv.Close()
	// still a readable font with the same name, but not the original bytes
	p := write(t, filepath.Join(dir, popSHA[:8]+"-Poppins-Regular.ttf"), append(bytes.Clone(poppins), 0, 0, 0, 0))
	write(t, statePath, make([]byte, 100))

	a, _ := testAgent(t, srv.URL, dir)
	res, err := a.Sync(context.Background(), false)
	if err != nil || len(res.Added) != 1 || len(res.Errors) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if !fileHasHash(p, popSHA) {
		t.Fatal("damaged font not replaced")
	}
}

// Type 1 fonts keep their metrics files; without them they are reinstalled.
func TestSyncReadoptsMetrics(t *testing.T) {
	for _, complete := range []bool{true, false} {
		statePath, dir := isolate(t)
		pfb, pfm := []byte("outlines"), []byte("metrics")
		sha := shaOf(pfb)
		ms := &manifestServer{policy: "skip", files: map[string][]byte{sha: pfb, shaOf(pfm): pfm}, fonts: []protocol.ManifestFont{
			{ID: 1, SHA256: sha, Filename: "Demo.pfb", FullName: "Demo", Format: "pfb", Kind: "type1",
				Extras: []protocol.ManifestExtra{{SHA256: shaOf(pfm), Ext: ".pfm"}}},
		}}
		srv := httptest.NewServer(ms.handler())
		write(t, filepath.Join(dir, sha[:8]+"-Demo.pfb"), pfb)
		metrics := filepath.Join(dir, sha[:8]+"-Demo.pfm")
		if complete {
			write(t, metrics, pfm)
		}
		write(t, statePath, make([]byte, 100))
		a, _ := testAgent(t, srv.URL, dir)
		res, err := a.Sync(context.Background(), false)
		srv.Close()
		if err != nil || len(res.Errors) != 0 || (len(res.Added) == 0) != complete {
			t.Fatalf("complete=%v: %+v %v", complete, res, err)
		}
		st, _ := LoadState()
		if f := st.Fonts[sha]; f == nil || f.Kind != "type1" || len(f.Extras) != 1 || f.Extras[0] != metrics || !exists(metrics) {
			t.Fatalf("complete=%v: %+v", complete, f)
		}
	}
}

// Without a server answer the fonts are known again too, so that
// disconnecting (or a revoked device) still removes them.
func TestRecoverWithoutServer(t *testing.T) {
	statePath, dir := isolate(t)
	poppins, popSHA := testdataFont(t, "Poppins-Regular.ttf")
	p := write(t, filepath.Join(dir, popSHA[:8]+"-Poppins-Regular.ttf"), poppins)
	srv := httptest.NewServer(nil)
	srv.Close()
	a, _ := testAgent(t, srv.URL, dir)

	write(t, statePath, make([]byte, 100))
	_, err := a.Sync(context.Background(), false)
	var local *LocalError
	if err == nil || errors.As(err, &local) {
		t.Fatalf("expected a connection error, got %v", err)
	}
	if st, _ := LoadState(); st.Fonts[popSHA] == nil || !exists(p) {
		t.Fatal("font not adopted while the server is unreachable")
	}

	write(t, statePath, make([]byte, 100))
	if removed, failed, err := a.RemoveAll(); removed != 1 || failed != 0 || err != nil || exists(p) {
		t.Fatalf("RemoveAll: %d %d %v", removed, failed, err)
	}
}

// Offline limits still apply when the state is damaged and the server can't
// be reached: counted from the last contact with the server.
func TestRecoverKeepsOfflineLimit(t *testing.T) {
	statePath, dir := isolate(t)
	poppins, popSHA := testdataFont(t, "Poppins-Regular.ttf")
	ms := &manifestServer{policy: "skip", files: map[string][]byte{popSHA: poppins}, fonts: []protocol.ManifestFont{
		{ID: 1, SHA256: popSHA, Filename: "Poppins-Regular.ttf", FullName: "Poppins Regular", Format: "ttf", LeaseDays: 7},
	}}
	srv := httptest.NewServer(ms.handler())
	defer srv.Close()
	a, _ := testAgent(t, srv.URL, dir)
	if _, err := a.Sync(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	st, _ := LoadState()
	font := st.Fonts[popSHA].Path
	srv.Close()

	for _, c := range []struct {
		written time.Duration // age of the last contact
		stays   bool
	}{{-48 * time.Hour, true}, {6 * 24 * time.Hour, true}, {8 * 24 * time.Hour, false}} {
		write(t, statePath, make([]byte, 100))
		at := time.Now().Add(-c.written)
		if err := os.Chtimes(statePath, at, at); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Sync(context.Background(), false); err == nil {
			t.Fatal("server should be unreachable")
		}
		st, err := LoadState()
		if err != nil {
			t.Fatal(err)
		}
		if exists(font) != c.stays || (len(st.Paused) == 0) != c.stays {
			t.Fatalf("written %v ago: exists=%v paused=%v", c.written, exists(font), st.Paused)
		}
	}
}

// Failed syncs don't move the last contact forward, and the limits are
// recorded even if the server was not reached since the update.
func TestOfflineSyncKeepsLastContact(t *testing.T) {
	statePath, dir := isolate(t)
	data := []byte("font")
	sha := shaOf(data)
	font := write(t, filepath.Join(dir, sha[:8]+"-Demo.ttf"), data)
	contact := time.Now().Add(-6 * 24 * time.Hour)
	// as left by a version without leases.json
	if err := writeJSONFile(statePath, &State{LastSync: contact, Fonts: map[string]*Installed{
		sha: {SHA256: sha, Path: font, FullName: "Demo", LeaseDays: 7}}}, 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(nil)
	srv.Close()
	a, _ := testAgent(t, srv.URL, dir)
	if _, err := a.Sync(context.Background(), false); err == nil {
		t.Fatal("server should be unreachable")
	}
	fi, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if d := fi.ModTime().Sub(contact).Abs(); d > 2*time.Second {
		t.Fatalf("state dated %v away from the last contact", d)
	}
	write(t, statePath, make([]byte, 100))
	if err := os.Chtimes(statePath, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Sync(context.Background(), false); err == nil {
		t.Fatal("server should be unreachable")
	}
	st, err := LoadState()
	if err != nil || st.Fonts[sha] == nil || st.Fonts[sha].LeaseDays != 7 || st.LastSync.Sub(contact).Abs() > 2*time.Second {
		t.Fatalf("after the damage: %+v %v", st, err)
	}
}

// A font file damaged by a crash is replaced after the next start, although
// the server's font list has not changed.
func TestDamagedFontFoundAtStart(t *testing.T) {
	_, dir := isolate(t)
	poppins, popSHA := testdataFont(t, "Poppins-Regular.ttf")
	ms := &manifestServer{policy: "skip", files: map[string][]byte{popSHA: poppins}, fonts: []protocol.ManifestFont{
		{ID: 1, SHA256: popSHA, Filename: "Poppins-Regular.ttf", FullName: "Poppins Regular", Format: "ttf"},
	}}
	srv := httptest.NewServer(ms.handler())
	defer srv.Close()
	a, _ := testAgent(t, srv.URL, dir)
	if _, err := a.Sync(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	st, _ := LoadState()
	font := st.Fonts[popSHA].Path

	a, _ = testAgent(t, srv.URL, dir) // restarted, nothing damaged
	if res, err := a.Sync(context.Background(), false); err != nil || !res.Unchanged {
		t.Fatalf("intact fonts: %+v %v", res, err)
	}
	write(t, font, make([]byte, len(poppins)))
	a, _ = testAgent(t, srv.URL, dir)
	if res, err := a.Sync(context.Background(), false); err != nil || len(res.Added) != 1 || !fileHasHash(font, popSHA) {
		t.Fatalf("damaged font: %+v %v", res, err)
	}
	if res, err := a.Sync(context.Background(), false); err != nil || !res.Unchanged {
		t.Fatalf("after the repair: %+v %v", res, err)
	}
}

// Problems on this computer and an unreachable server have separate
// messages, and both reach the log.
func TestControllerSyncErrors(t *testing.T) {
	srv := httptest.NewServer(nil)
	srv.Close()
	for _, c := range []struct {
		name  string
		local bool
		phase Phase
		event string
	}{
		{"local", true, PhaseLocalError, "Problem on this computer: "},
		{"offline", false, PhaseOffline, "Server unreachable: "},
	} {
		t.Run(c.name, func(t *testing.T) {
			statePath, _ := isolate(t)
			if c.local { // a folder in its place: can't be read on any system
				if err := os.Mkdir(statePath, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			var log bytes.Buffer
			ctl := NewController(slog.New(slog.NewTextHandler(&log, nil)))
			ctl.startLoop(&Config{Server: srv.URL, Token: "dev-token"})
			for deadline := time.Now().Add(20 * time.Second); ctl.Status().Phase == PhaseStarting && time.Now().Before(deadline); {
				time.Sleep(10 * time.Millisecond)
			}
			st := ctl.Status()
			ctl.Stop() // the loop has ended: log can be read
			if st.Phase != c.phase || st.Detail == "" {
				t.Fatalf("status: %+v", st)
			}
			if ev := ctl.Events(); len(ev) != 1 || !strings.HasPrefix(ev[0].Text, c.event) {
				t.Fatalf("events: %+v", ev)
			}
			if !strings.Contains(log.String(), "sync failed") {
				t.Fatalf("not logged: %q", log.String())
			}
		})
	}
}

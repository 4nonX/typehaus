package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/4nonX/typehaus/internal/fontmeta"
	"github.com/4nonX/typehaus/internal/protocol"
)

// LocalError is a sync failure caused by this computer (state file not
// readable or writable), not by the server or the connection to it.
type LocalError struct{ Err error }

func (e *LocalError) Error() string { return e.Err.Error() }
func (e *LocalError) Unwrap() error { return e.Err }

// ownName matches the file names installOne creates, after the platform's
// prefix: the first 8 characters of the SHA-256, a dash and the name.
var ownName = regexp.MustCompile(`^([0-9a-f]{8})-.`)

// ownNameHash returns the hash prefix in a file name the agent created, or
// "" for any other name.
func (a *Agent) ownNameHash(name string) string {
	rest, ok := strings.CutPrefix(name, a.sys.filePrefix())
	if !ok {
		return ""
	}
	if m := ownName.FindStringSubmatch(rest); m != nil {
		return m[1]
	}
	return ""
}

// ownFile reports whether p lies in the agent's font folder under a name the
// agent gave it. Such a file is never a font installed outside typehaus.
func (a *Agent) ownFile(p string) bool {
	dir, err := a.sys.fontDir()
	return err == nil && filepath.Clean(filepath.Dir(p)) == filepath.Clean(dir) && a.ownNameHash(filepath.Base(p)) != ""
}

// recoverFonts rebuilds the list of installed fonts from the font folder
// after state.json was damaged. A file counts as installed by the agent if
// its SHA-256 matches the one in its name. All of them are adopted, also
// those no longer switched on: Sync then removes these like any other font.
// Files with such a name but different content are left alone.
//
// It reports false if a file could not be read; the state then stays marked
// as recovering and the next sync searches again.
func (a *Agent) recoverFonts(st *State) bool {
	a.log.Warn("state.json was damaged, searching the font folder for fonts installed earlier", "damaged_copy", st.Recovering)
	dir, err := a.sys.fontDir()
	if err != nil {
		a.log.Warn("could not find the font folder", "err", err)
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		a.log.Warn("could not read the font folder", "err", err)
		return false
	}
	known := map[string]bool{}
	for _, f := range st.Fonts {
		known[f.Path] = true
	}
	extras := map[string][]string{} // companion files by name without extension
	stem := func(name string) string { return strings.TrimSuffix(name, filepath.Ext(name)) }
	isExtra := func(name string) bool { return fontmeta.CompanionExts[strings.ToLower(filepath.Ext(name))] }
	for _, e := range entries {
		if e.Type().IsRegular() && a.ownNameHash(e.Name()) != "" && isExtra(e.Name()) {
			extras[stem(e.Name())] = append(extras[stem(e.Name())], filepath.Join(dir, e.Name()))
		}
	}
	leases := loadLeases()
	complete, adopted := true, 0
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		short := a.ownNameHash(e.Name())
		if short == "" || !e.Type().IsRegular() || isExtra(e.Name()) || known[p] {
			continue
		}
		sha, err := hashFile(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			a.log.Warn("could not read font file, will retry", "file", p, "err", err)
			complete = false
			continue
		}
		if !strings.HasPrefix(sha, short) {
			a.log.Warn("font file does not match its name, leaving it alone", "file", p)
			continue
		}
		inst := &Installed{SHA256: sha, Path: p, FullName: e.Name(), Extras: extras[stem(e.Name())], LeaseDays: leases[sha], Adopted: true}
		if faces := scanFontFile(p); len(faces) > 0 {
			inst.FullName, inst.Family, inst.Style, inst.Kind = faces[0].FullName, faces[0].Family, faces[0].Style, faces[0].Kind
		}
		if _, dup := st.Fonts[sha]; dup {
			// the same font under a second name: one entry can't manage both
			if err := a.sys.uninstall(inst); err != nil {
				a.log.Warn("could not remove duplicate font file, will retry", "file", p, "err", err)
				complete = false
			}
			continue
		}
		a.sys.adopt(inst)
		st.Fonts[sha] = inst
		adopted++
	}
	if complete {
		st.Recovering = ""
	}
	a.log.Info("searched the font folder", "adopted", adopted, "complete", complete)
	return complete
}

// completeAdopted fills in what only the server knows about an adopted font
// and registers it again. It reports false if the font has to be installed
// anew, e.g. because its metrics files are missing or damaged.
func (a *Agent) completeAdopted(inst *Installed, mf protocol.ManifestFont) bool {
	for _, e := range mf.Extras {
		if p := extraWithExt(inst, e.Ext); p == "" || !fileHasHash(p, e.SHA256) {
			return false
		}
	}
	if inst.RegName == "" { // else keep the name it is registered under
		inst.FullName = mf.FullName
	}
	inst.Family, inst.Style, inst.Kind = mf.Family, mf.Style, mf.Kind
	if err := a.sys.install(inst); err != nil {
		a.log.Warn("could not register font again, reinstalling it", "font", inst.FullName, "err", err)
		return false
	}
	inst.Adopted = false
	return true
}

// checkFonts compares the installed fonts with their SHA-256, once after the
// agent started: a crash can damage font files too, and the regular check
// only notices missing ones. Clearing the ETag makes the server send the
// full font list, and Sync then reinstalls what doesn't match.
func (a *Agent) checkFonts(st *State) {
	if a.checked {
		return
	}
	a.checked = true
	for sha, f := range st.Fonts {
		if !f.PendingRemoval && !fileHasHash(f.Path, sha) {
			a.log.Warn("font file is missing or damaged, will reinstall it", "font", f.FullName, "file", f.Path)
			st.ETag = ""
		}
	}
}

// lastContact returns when the server was last reached according to the date
// of the state file (see writeState), for a state whose content is damaged.
// Never in the future, which would count as a clock that was set back.
func lastContact(p string) time.Time {
	now := time.Now()
	if fi, err := os.Stat(p); err == nil && fi.ModTime().Before(now) {
		return fi.ModTime()
	}
	return now
}

func leasesPath() (string, error) {
	d, err := ConfigDir()
	return filepath.Join(d, "leases.json"), err
}

// loadLeases returns the offline limits in days by SHA-256. They are kept
// apart from the state, so that they still apply to fonts adopted while the
// server is unreachable.
func loadLeases() map[string]int {
	out := map[string]int{}
	if p, err := leasesPath(); err == nil {
		if b, err := os.ReadFile(p); err == nil && json.Unmarshal(b, &out) != nil {
			return nil
		}
	}
	return out
}

// saveLeases records the offline limits of the installed fonts. The file is
// written only when a limit changed, so a crash hardly ever hits it.
func (a *Agent) saveLeases(st *State) {
	leases := map[string]int{}
	for sha, f := range st.Fonts {
		if f.LeaseDays > 0 {
			leases[sha] = f.LeaseDays
		}
	}
	if old := loadLeases(); old != nil && maps.Equal(old, leases) {
		return
	}
	p, err := leasesPath()
	if err == nil {
		err = writeJSONFile(p, leases, 0o600)
	}
	if err != nil {
		a.log.Warn("could not save offline limits", "err", err)
	}
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

package syncer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/bundle"
	"github.com/aslafy-z/hauth/internal/source"
	"github.com/aslafy-z/hauth/internal/store"
)

// how says what a sync is for.
type how struct {
	// mine picks the logins that someone just decided on here: they win. hash is
	// "" for one that is not here.
	mine func(name, hash string) bool
	// starts takes missing files for lost ones: no sign-out was seen.
	starts bool
	// restore brings back each login that is missing here, whatever took it away.
	restore bool
	// settings stores the settings too when only they changed.
	settings bool
	// settled leaves files that a CLI may still be writing for later.
	settled bool
}

// ErrNoLogin says that there is nothing of what someone decided on: no login,
// or one whose token is in the keyring of this machine.
var ErrNoLogin = errors.New("the files here hold no login to store")

// errMoved asks for another try: the files here or the store changed meanwhile.
var errMoved = errors.New("files or store changed meanwhile")

// sync brings the logins of a CLI here and in the store together. It compares
// them one by one, since one file may have those to several servers, each time
// with what was last the same on both sides: the side that changed since then
// gives its login to the other. It reports whether it stored something.
func (s *Syncer) sync(ctx context.Context, a adapter.Adapter, h how) (pushed bool, err error) {
	if a.Refresh() == adapter.RefreshNone {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	free, err := s.take(ctx, a.Name())
	if err != nil {
		return false, err
	}
	defer free()
	for range 5 {
		p, err := s.once(ctx, a, h)
		pushed = pushed || p
		if !errors.Is(err, errMoved) {
			return pushed, err
		}
	}
	return pushed, errMoved
}

func (s *Syncer) once(ctx context.Context, a adapter.Adapter, h how) (pushed bool, err error) {
	name := a.Name()
	if h.mine == nil && (s.paused(name) || fromEnv(a)) {
		return false, nil
	}
	c := comparison{a: a, h: h}
	var broken error
	b, rev, err := s.cfg.Store.Get(ctx, s.cfg.User, name)
	switch {
	case errors.Is(err, store.ErrNotFound):
		c.empty, c.deleted = true, errors.Is(err, store.ErrDeleted)
		rev = ""
	case err != nil:
		return false, err
	default:
		if c.stored, err = bundle.Open(b); err != nil {
			// The next login that changes replaces it.
			c.empty, broken = true, fmt.Errorf("stored rev %s: %w", rev, err)
		}
		maps.DeleteFunc(c.stored, func(rel string, _ []byte) bool { return !bundle.MatchesPattern(rel, a.Paths()) })
		c.old = !c.empty && b.Manifest.Logins == nil
	}
	if c.local, err = bundle.Read(s.cfg.Home, a.Paths()); err != nil {
		return false, err
	}
	c.here, c.there = source.Logins(a, c.local), source.Logins(a, c.stored)
	maps.DeleteFunc(c.there, func(_, hash string) bool { return hash == adapter.InKeyring })
	if c.record, c.managed = source.LoadRestored(s.cfg.StateDir, name); c.managed && c.record.Logins == nil {
		c.record.Logins = c.before020(s.cfg.Home, b.Manifest)
	}
	for login, hash := range c.record.Sent {
		// It is stored, or was until someone replaced it.
		stored := c.there[login] == hash || slices.Contains(b.Manifest.Past, hash)
		if was := c.record.Logins[login]; stored && was != hash {
			set(c.record.Logins, login, hash)
			if was != "" {
				c.record.Past = remember(c.record.Past, was)
			}
		}
	}
	c.base = maps.Clone(c.record.Logins)
	if h.mine == nil && !maps.Equal(c.here, c.base) {
		if h.settled && !s.settled(a) {
			return false, nil
		}
		if c.managed && c.cutLine() {
			return false, fmt.Errorf("a login file of %s ends in the middle of a line", name)
		}
	}

	if h.restore {
		maps.DeleteFunc(c.base, func(login, _ string) bool { return c.here[login] == "" })
	}
	if len(c.here) > 0 {
		source.ClearSignedOut(s.cfg.StateDir, name)
	} else if h.mine == nil && !h.restore {
		switch {
		case source.SignedOut(s.cfg.StateDir, name):
			if !c.managed {
				return false, nil
			}
		case h.starts, source.CutShort(a, s.cfg.Home): // the files got lost
			c.base = nil
		case c.managed:
			if err := source.MarkSignedOut(s.cfg.StateDir, name); err != nil {
				return false, err
			}
		}
	}
	if !c.managed && h.mine == nil && !c.known() {
		if h.restore {
			s.logf("restore %s: skipped, the login here is not from hauth", name)
		}
		return false, nil
	}

	c.past, c.ended = b.Manifest.Past, b.Manifest.Ended
	c.compare()
	if h.mine != nil && !c.decided {
		return false, ErrNoLogin
	}
	if broken != nil && !c.push {
		return false, broken
	}
	m := b.Manifest
	if next := c.next(); c.push || h.settings && !c.empty && len(c.apart) == 0 && !maps.EqualFunc(next, c.stored, bytes.Equal) {
		logins := source.Logins(a, next)
		if !maps.Equal(logins, c.want) {
			return false, fmt.Errorf("the files of %s cannot be merged with the stored ones", name)
		}
		if c.managed && len(c.sent) > 0 {
			r := c.record
			r.Harness, r.Sent = name, c.sent
			if err := source.SaveRestored(s.cfg.StateDir, r); err != nil {
				return false, err
			}
		}
		if len(logins) == 0 {
			if err := s.cfg.Store.Delete(ctx, s.cfg.User, name, bundle.Manifest{Past: c.past, Ended: c.ended}); err != nil && !errors.Is(err, store.ErrNotFound) {
				return false, err
			}
		} else {
			nb, err := bundle.Build(name, s.cfg.Instance, next, a.IdentityPaths())
			if err != nil {
				return false, err
			}
			nb.Manifest.Logins, nb.Manifest.Past, nb.Manifest.Ended = logins, c.past, c.ended
			if _, err := s.cfg.Store.Put(ctx, s.cfg.User, name, nb, rev); errors.Is(err, store.ErrCASConflict) {
				return false, errMoved
			} else if err != nil {
				return false, err
			}
			m = nb.Manifest
			s.logf("push %s: %d files", name, len(next))
		}
		s.recordErr(name, nil)
		pushed = true
	}
	if len(c.taken) > 0 {
		if err := s.write(ctx, &c); err != nil {
			return pushed, err
		}
		source.ClearSignedOut(s.cfg.StateDir, name)
		s.logf("restore %s: rev %s from %s", name, rev, b.Manifest.Instance)
	}
	if c.managed && maps.Equal(c.agreed, c.record.Logins) && c.record.Sent == nil && c.record.Leaving == nil || !c.managed && len(c.agreed) == 0 {
		return pushed, nil
	}
	m.Harness, m.Logins, m.Past, m.Ended = name, c.agreed, c.past, c.ended
	return pushed, source.SaveRestored(s.cfg.StateDir, source.Record{Manifest: m, Replaced: c.replaced})
}

// write brings the taken logins here.
func (s *Syncer) write(ctx context.Context, c *comparison) error {
	unlock, err := s.lockFiles(ctx, c.a)
	if err != nil {
		return err
	}
	defer unlock()
	if c.h.mine == nil && s.paused(c.a.Name()) {
		return errMoved
	}
	now, err := bundle.Read(s.cfg.Home, c.a.IdentityPaths())
	if err != nil {
		return err
	}
	local := only(c.a, c.local)
	if !maps.EqualFunc(now, local, bytes.Equal) {
		return errMoved
	}
	next := only(c.a, mix(c.a, c.local, c.stored, c.taken))
	after := source.Logins(c.a, next)
	for _, name := range c.taken {
		if after[name] != c.there[name] {
			return fmt.Errorf("the stored files of %s cannot be merged with the ones here", c.a.Name())
		}
	}
	for rel, content := range c.stored {
		if isLogin(c.a, rel) {
			continue
		}
		if m, ok := c.a.(adapter.FileMerger); ok {
			local, err := os.ReadFile(filepath.Join(s.cfg.Home, filepath.FromSlash(rel)))
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			content = m.MergeFile(rel, local, content)
		}
		next[rel] = content
	}
	for rel, content := range next {
		if err := bundle.Place(s.cfg.Home, rel, content); err != nil {
			return err
		}
	}
	for rel := range local {
		if _, stays := next[rel]; !stays {
			if err := bundle.Remove(s.cfg.Home, rel); err != nil {
				return err
			}
		}
	}
	return nil
}

// comparison is what one CLI has here and in the store. A login is its hash, or
// "" when there is none.
type comparison struct {
	a adapter.Adapter
	h how

	local, stored     map[string][]byte // files
	here, there, base map[string]string // logins; base has what was last the same
	record            source.Record
	managed           bool
	empty, deleted    bool // nothing is stored; someone deleted it
	old               bool // stored by hauth 0.2.0, which knows files only

	push         bool
	sent         map[string]string // the logins of here that it is for
	decided      bool              // there is a login that mine picked
	want         map[string]string // what is to be stored
	agreed       map[string]string // what is the same on both sides after that
	taken, apart []string          // logins that come from the store; that stay different
	past         []string          // logins that others replaced, at first as the store knows them
	ended        []string          // those of them that a sign-in replaced
	replaced     []string          // those of them that were here when a stored one came
}

// known reports whether all the logins here are the stored ones: hauth may
// manage them from now on.
func (c *comparison) known() bool {
	for name, hash := range c.here {
		if c.there[name] != hash {
			return false
		}
	}
	return true
}

func set(logins map[string]string, name, hash string) {
	if delete(logins, name); hash != "" {
		logins[name] = hash
	}
}

// cutLine reports whether a file of a CLI that writes one line after another
// stops in the middle of one: a token may be there in part.
func (c *comparison) cutLine() bool {
	if _, ok := c.a.(adapter.Hosted); !ok {
		return false
	}
	for _, content := range only(c.a, c.local) {
		if len(content) > 0 && content[len(content)-1] != '\n' {
			return true
		}
	}
	return false
}

// before020 finds what was last the same from the record of hauth 0.2.0, which
// knew files only.
func (c *comparison) before020(home string, stored bundle.Manifest) map[string]string {
	hashes := func(m bundle.Manifest) map[string]string {
		out := map[string]string{}
		for _, f := range m.Files {
			if f.Identity {
				out[f.Path] = f.SHA256
			}
		}
		return out
	}
	switch {
	case source.Matches(c.a, home, c.record.Manifest):
		return maps.Clone(c.here)
	case maps.Equal(hashes(c.record.Manifest), hashes(stored)):
		return maps.Clone(c.there)
	}
	return map[string]string{}
}

type verdict int

const (
	same   verdict = iota
	ours           // the login here goes to the store
	theirs         // the stored one comes here
	apart          // each side keeps its own
)

func (c *comparison) compare() {
	c.want, c.agreed, c.sent = map[string]string{}, map[string]string{}, map[string]string{}
	c.replaced = c.record.Replaced
	var old, ended []string
	names := map[string]bool{}
	signsIn, changed := false, false
	for _, logins := range []map[string]string{c.here, c.there, c.base} {
		for name := range logins {
			names[name] = true
		}
	}
	for name := range names {
		now := c.here[name]
		if now == adapter.InKeyring {
			continue
		}
		if c.mine(name, now) {
			c.decided = true
			signsIn = signsIn || now != ""
		}
		changed = changed || now != "" && now != c.base[name]
	}
	// Into an empty store goes everything: what was left out would look signed
	// out.
	fill := c.empty && (signsIn || changed && !c.deleted)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		now, stored, was := c.here[name], c.there[name], c.base[name]
		v := c.judge(name, now, stored, was)
		mine := c.mine(name, now) || c.leaving(name, now)
		if c.empty && (now != "" || !mine) {
			v = apart
			if fill && now != "" && now != adapter.InKeyring {
				v = ours
			}
		}
		for _, hash := range []string{c.record.Logins[name], stored} {
			if hash != "" {
				old = append(old, hash)
				if v == ours && mine {
					ended = append(ended, hash)
				}
			}
		}
		switch v {
		case same, ours:
			if v == ours {
				c.push = true
				c.sent[name] = now
			}
			set(c.want, name, now)
			set(c.agreed, name, now)
		case theirs:
			c.taken = append(c.taken, name)
			if now != "" {
				old = append(old, now)
				c.replaced = remember(c.replaced, now)
			}
			set(c.want, name, stored)
			set(c.agreed, name, stored)
		case apart:
			c.apart = append(c.apart, name)
			set(c.want, name, stored)
			if c.deleted && now != "" && now != adapter.InKeyring {
				was = now // the next sign-in elsewhere is for here too
			}
			set(c.agreed, name, was)
		}
	}
	inUse := func(hash string) bool {
		for _, logins := range []map[string]string{c.want, c.agreed} {
			for _, h := range logins {
				if h == hash {
					return true
				}
			}
		}
		return false
	}
	c.past = slices.DeleteFunc(remember(c.past, slices.Concat(c.record.Past, old)...), inUse)
	c.ended = slices.DeleteFunc(remember(c.ended, slices.Concat(c.record.Ended, ended)...), inUse)
}

// remember adds hashes to the last ones, enough for days of renewals.
func remember(hashes []string, more ...string) []string {
	const most = 200
	out := slices.Clone(hashes)
	for _, hash := range more {
		out = append(slices.DeleteFunc(out, func(h string) bool { return h == hash }), hash)
	}
	return out[max(0, len(out)-most):]
}

// mine reports whether someone just decided on a login here.
func (c *comparison) mine(name, now string) bool { return c.h.mine != nil && c.h.mine(name, now) }

// leaving reports whether hauth signed out here before, and could not store it.
func (c *comparison) leaving(name, now string) bool {
	return now == "" && slices.Contains(c.record.Leaving, name)
}

func (c *comparison) judge(name, now, stored, was string) verdict {
	stable := c.a.Refresh() == adapter.RefreshStable
	switch {
	case now == stored:
		return same
	case now == adapter.InKeyring:
		return apart
	case c.mine(name, now):
		return ours
	case c.leaving(name, now) && (stored == was || !stable && !slices.Contains(c.ended, was)):
		return ours // unless someone signed in since then
	case now == "" && was == "":
		return theirs
	case now == "": // signed out here by hand
		return apart
	case stored == was: // only this side changed
		// A CLI writes back at its end what it had read at its start.
		switch back := slices.Contains(c.record.Replaced, now); {
		case back && c.h.mine != nil, back && !stable && stored != "":
			return theirs
		case back && stored == "": // or someone signs in with the same token again
			return apart
		}
		return ours
	case slices.Contains(c.past, now), !stable && slices.Contains(c.ended, was):
		return theirs // whoever stored it knew this one, or signed in anew
	case slices.Contains(c.record.Past, stored), c.old && stored == "": // put back by who did not know
		return ours
	case now == was:
		return theirs
	case stable && was != "": // someone changed it: these do not by themselves
		return ours
	}
	// Two sign-ins, or two renewals: nothing says which one is the newest.
	return apart
}

// next returns the files to store: those here, with the stored logins that are
// not to be replaced.
func (c *comparison) next() map[string][]byte {
	files := map[string][]byte{}
	filter, _ := c.a.(adapter.FileFilter)
	for rel, content := range c.local {
		if filter != nil {
			var ok bool
			if content, ok = filter.FilterFile(rel, content); !ok {
				continue
			}
		}
		if !isLogin(c.a, rel) || len(bytes.TrimSpace(content)) > 0 {
			files[rel] = content
		}
	}
	for rel, content := range c.stored {
		if _, ok := files[rel]; !ok && !isLogin(c.a, rel) {
			files[rel] = content // missing here, or half written
		}
	}
	return mix(c.a, files, c.stored, slices.Concat(c.taken, c.apart))
}

func isLogin(a adapter.Adapter, rel string) bool {
	return bundle.MatchesPattern(rel, a.IdentityPaths())
}

// only leaves the files that say who is signed in.
func only(a adapter.Adapter, files map[string][]byte) map[string][]byte {
	files = maps.Clone(files)
	maps.DeleteFunc(files, func(rel string, _ []byte) bool { return !isLogin(a, rel) })
	return files
}

// mix returns files with the named logins as from has them, and without those
// that it does not have.
func mix(a adapter.Adapter, files, from map[string][]byte, names []string) map[string][]byte {
	if len(names) == 0 {
		return files
	}
	out := maps.Clone(files)
	theirs := only(a, from)
	reader, ok := a.(adapter.LoginReader)
	if !ok {
		maps.DeleteFunc(out, func(rel string, _ []byte) bool { return isLogin(a, rel) })
		maps.Copy(out, theirs)
		return out
	}
	rels := only(a, files)
	maps.Copy(rels, theirs)
	for rel := range rels {
		content, other := files[rel], theirs[rel]
		if len(bytes.TrimSpace(content)) == 0 {
			// Its settings are better than none.
			var left []string
			for name := range reader.Logins(rel, other) {
				if !slices.Contains(names, name) {
					left = append(left, name)
				}
			}
			content = other
			if len(left) > 0 {
				content = reader.SetLogins(rel, other, nil, left)
			}
		} else {
			content = reader.SetLogins(rel, content, other, names)
		}
		if len(bytes.TrimSpace(content)) == 0 { // an empty file looks like a lost one
			delete(out, rel)
		} else {
			out[rel] = content
		}
	}
	return out
}

func fromEnv(a adapter.Adapter) bool {
	return slices.ContainsFunc(a.EnvAuth(), func(spec adapter.EnvAuthSpec) bool { return os.Getenv(spec.Var) != "" })
}

// lockFiles keeps the files of a CLI that hauth itself calls from changing below
// such a call, which may write back what it read first.
func (s *Syncer) lockFiles(ctx context.Context, a adapter.Adapter) (unlock func(), err error) {
	if _, ok := a.(adapter.Hosted); !ok {
		return func() {}, nil
	}
	return common.LockCLI(ctx, s.cfg.Home, a.Name())
}

// settled reports whether the CLI has finished writing its files.
func (s *Syncer) settled(a adapter.Adapter) bool {
	rels, err := bundle.ExpandGlobs(s.cfg.Home, a.IdentityPaths())
	if err != nil {
		return false
	}
	for _, rel := range rels {
		info, err := os.Stat(filepath.Join(s.cfg.Home, filepath.FromSlash(rel)))
		if err != nil || time.Since(info.ModTime()) < s.cfg.Debounce {
			return false
		}
	}
	return true
}

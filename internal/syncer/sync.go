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
	// out is a sign-out of everything here: no stored login comes in its place.
	out bool
	// starts takes missing files for lost ones: no sign-out was seen.
	starts bool
	// restore brings back each login that is missing here, whatever took it away.
	restore bool
	// came reports whether a login came here while a CLI was signing in, which
	// drops it when it writes back what it had read before.
	came func(name string) bool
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
	from020 := false
	b, rev, err := s.cfg.Store.Get(ctx, s.cfg.User, name)
	switch {
	case errors.Is(err, store.ErrNotFound):
		c.empty = true
		rev = ""
	case err != nil:
		return false, err
	default:
		if c.stored, err = bundle.Open(b); err != nil {
			// The next login that changes replaces it.
			c.empty, c.waits, broken = true, true, fmt.Errorf("stored rev %s: %w", rev, err)
		}
		maps.DeleteFunc(c.stored, func(rel string, _ []byte) bool { return !bundle.MatchesPattern(rel, a.Paths()) })
		c.old = !c.empty && b.Manifest.Logins == nil
	}
	read := time.Now()
	if c.local, err = bundle.Read(s.cfg.Home, a.Paths()); err != nil {
		return false, err
	}
	c.here, c.there = source.Logins(a, c.local), source.Logins(a, c.stored)
	maps.DeleteFunc(c.there, func(_, hash string) bool { return hash == adapter.InKeyring })
	if c.record, c.managed = source.LoadRestored(s.cfg.StateDir, name); c.managed && c.record.Logins == nil {
		// hauth 0.2.0 leaves nothing in the store when it signs out.
		c.record.Logins, c.waits = c.before020(s.cfg.Home, b.Manifest), true
		from020 = !c.empty
	}
	for login, hash := range c.record.Sent {
		if was := c.record.Logins[login]; c.there[login] == hash && was != hash {
			set(c.record.Logins, login, hash)
			c.record.Past = join(c.record.Past, each(map[string]string{login: was}))
			c.record.Leaving = slices.DeleteFunc(c.record.Leaving, func(name string) bool { return name == login })
		}
	}
	c.base = maps.Clone(c.record.Logins)
	if h.mine == nil && !maps.Equal(c.here, c.base) {
		if h.settled && !s.settled(a, read) {
			return false, nil
		}
		if c.emptied() {
			if err := s.lookAgain(ctx, a, c.local); err != nil {
				return false, err
			}
		}
		if c.managed && c.cutLine() {
			return false, fmt.Errorf("a login file of %s ends in the middle of a line", name)
		}
	}

	maps.DeleteFunc(c.base, func(login, _ string) bool {
		return c.here[login] == "" && (h.restore || h.came != nil && h.came(login))
	})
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

	c.past, c.ended = join(c.record.Past, b.Manifest.Past), join(c.record.Ended, b.Manifest.Ended)
	c.compare()
	if h.mine != nil && !c.decided && !h.out {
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
			err := s.cfg.Store.Delete(ctx, s.cfg.User, name, rev, bundle.Manifest{Past: c.past, Ended: c.ended})
			if errors.Is(err, store.ErrCASConflict) {
				return false, errMoved
			} else if err != nil && !errors.Is(err, store.ErrNotFound) {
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
	if h.out && len(c.want) == 0 {
		source.ClearRestored(s.cfg.StateDir, name)
		return pushed, nil
	}
	known := maps.Equal(c.agreed, c.record.Logins) && maps.EqualFunc(c.past, c.record.Past, slices.Equal)
	if c.managed && known && !from020 && c.record.Sent == nil && c.record.Leaving == nil || !c.managed && len(c.agreed) == 0 {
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
	empty             bool // nothing is stored
	waits             bool // an empty store stays so until a login changes
	old               bool // stored by hauth 0.2.0, which knows files only

	push         bool
	sent         map[string]string   // the logins of here that it is for
	decided      bool                // there is a login that mine picked
	signsIn      bool                // and it is here
	want         map[string]string   // what is to be stored
	agreed       map[string]string   // what is the same on both sides after that
	taken, apart []string            // logins that come from the store; that stay different
	past, ended  map[string][]string // as in the manifest, from the store and the record of here
	replaced     map[string][]string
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

// emptied reports whether a login file is there with nothing in it, as one that
// a CLI is about to write. A sign-out does not leave that.
func (c *comparison) emptied() bool {
	for _, content := range only(c.a, c.local) {
		if len(content) == 0 {
			return true
		}
	}
	return false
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
	past, ended := maps.Clone(c.past), maps.Clone(c.ended)
	names := map[string]bool{}
	for _, logins := range []map[string]string{c.here, c.there, c.base} {
		for name := range logins {
			names[name] = true
		}
	}
	// Into an empty store goes everything that nobody signed out of: what was
	// left out would look signed out.
	fill := !c.waits
	for name := range names {
		now := c.here[name]
		if now == adapter.InKeyring {
			continue
		}
		mine := c.mine(name, now)
		c.decided, c.signsIn = c.decided || mine, c.signsIn || mine && now != ""
		fill = fill || c.empty && now != "" && (mine || now != c.base[name])
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		now, stored, was, last := c.here[name], c.there[name], c.base[name], c.record.Logins[name]
		v := c.judge(name, now, stored, was)
		var old []string
		ends := false
		// An empty store takes no login away, but one that someone signed out of
		// and that a sign-in to another server wrote back.
		if v == ours && c.empty && !fill || v == theirs && c.empty && (!c.signsIn || !c.over(name, now)) {
			v = apart
		}
		switch v {
		case same, ours:
			if last != now {
				old = append(old, last)
			}
			if v == ours {
				c.push = true
				c.sent[name] = now
				old = append(old, stored)
				ends = c.mine(name, now) || c.leaving(name, now)
			} else if now != "" && c.mine(name, now) && slices.ContainsFunc(c.past[name], func(hash string) bool { return hash != now && !c.over(name, hash) }) {
				c.push, ends = true, true // stored before anybody said that it is a sign-in
			}
			set(c.want, name, now)
			set(c.agreed, name, now)
		case theirs:
			c.taken = append(c.taken, name)
			old = append(old, last, now)
			c.replaced = join(c.replaced, map[string][]string{name: {now}})
			set(c.want, name, stored)
			set(c.agreed, name, stored)
		case apart:
			c.apart = append(c.apart, name)
			set(c.want, name, stored)
			if c.h.out && now == "" {
				was = stored
			}
			set(c.agreed, name, was)
		}
		past = join(past, map[string][]string{name: old})
		if ends {
			ended = join(ended, map[string][]string{name: past[name]})
		}
		for _, hashes := range []map[string][]string{past, ended} {
			hashes[name] = slices.DeleteFunc(hashes[name], func(hash string) bool { return hash == c.want[name] })
			if len(hashes[name]) == 0 {
				delete(hashes, name)
			}
		}
	}
	c.past, c.ended = past, ended
}

// join adds up hashes by login, the last ones of each: enough for days of
// renewals.
func join(all ...map[string][]string) map[string][]string {
	const most = 200
	out := map[string][]string{}
	for _, hashes := range all {
		for name, more := range hashes {
			kept := slices.Clone(out[name])
			for _, hash := range more {
				if hash != "" {
					kept = append(slices.DeleteFunc(kept, func(h string) bool { return h == hash }), hash)
				}
			}
			if len(kept) > 0 {
				out[name] = kept[max(0, len(kept)-most):]
			}
		}
	}
	return out
}

// each gives the only hash of each login.
func each(logins map[string]string) map[string][]string {
	out := map[string][]string{}
	for name, hash := range logins {
		out[name] = []string{hash}
	}
	return out
}

// mine reports whether someone just decided on a login here.
func (c *comparison) mine(name, now string) bool { return c.h.mine != nil && c.h.mine(name, now) }

// leaving reports whether hauth signed out here before, and the store has not
// heard of it.
func (c *comparison) leaving(name, now string) bool {
	return now == "" && !c.h.restore && slices.Contains(c.record.Leaving, name)
}

// had reports whether a login had its day: others came in its place, or
// someone signed out of it.
func (c *comparison) had(name, hash string) bool { return slices.Contains(c.past[name], hash) }

// over reports whether a sign-in or a sign-out put an end to a login, and to
// what a CLI renewed from it.
func (c *comparison) over(name, hash string) bool { return slices.Contains(c.ended[name], hash) }

// gone reports whether someone signed out of a login that the store does not
// have. One that it never had is not gone.
func (c *comparison) gone(name, now, was string) bool {
	return c.had(name, now) || c.a.Refresh() != adapter.RefreshStable && c.had(name, was)
}

// wroteBack reports whether an old login is here again because a CLI got another
// one: it writes at its end all that it had read at its start.
func (c *comparison) wroteBack(name, now string) bool {
	if !c.had(name, now) || c.signsIn {
		return c.had(name, now)
	}
	if c.a.Refresh() == adapter.RefreshStable {
		return false
	}
	for other, hash := range c.here {
		if other != name && hash != c.base[other] {
			return true
		}
	}
	return false
}

func (c *comparison) judge(name, now, stored, was string) verdict {
	stable, last := c.a.Refresh() == adapter.RefreshStable, c.record.Logins[name]
	switch {
	case now == "" && stored == "" && was != "" && !c.had(name, was) && !c.mine(name, now) && !c.leaving(name, now):
		return apart // signed out here by hand, and the store lost it
	case now == stored:
		return same
	case now == adapter.InKeyring:
		return apart
	case c.mine(name, now):
		return ours
	case c.leaving(name, now) && (stored == last || !stable && !c.over(name, last)):
		return ours // unless someone signed in since then
	case now == "" && c.old && c.over(name, stored): // hauth 0.2.0 put it back
		return ours
	case now == "" && was == "" && !c.h.out:
		return theirs
	case now == "": // signed out here by hand
		return apart
	case stored == "" && !c.gone(name, now, was): // the store never had it
		return ours
	case stored == "" && was == "" && !c.wroteBack(name, now): // put back by hand
		return apart
	case stored == "":
		return theirs
	case stored == was: // only this side changed
		if c.wroteBack(name, now) || !stable && slices.Contains(c.record.Replaced[name], now) {
			return theirs
		}
		return ours
	case c.had(name, now), !stable && c.over(name, was):
		return theirs // whoever stored it knew this one, or signed in anew
	case slices.Contains(c.record.Past[name], stored): // put back by who did not know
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
	merger, _ := c.a.(adapter.FileMerger)
	for rel, content := range c.local {
		if stored, ok := c.stored[rel]; ok && merger != nil && len(c.taken) > 0 && !isLogin(c.a, rel) {
			content = merger.MergeFile(rel, content, stored) // as write leaves it here
		}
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

// lookAgain returns errMoved when the files of a CLI change within a moment.
// The date of a file tells too little about one that a CLI empties: for an
// instant it is empty, with the date it had before.
func (s *Syncer) lookAgain(ctx context.Context, a adapter.Adapter, seen map[string][]byte) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(s.cfg.Debounce):
	}
	now, err := bundle.Read(s.cfg.Home, a.Paths())
	if err == nil && !maps.EqualFunc(now, seen, bytes.Equal) {
		return errMoved
	}
	return err
}

// settled reports whether the CLI had finished writing its files at that time.
func (s *Syncer) settled(a adapter.Adapter, at time.Time) bool {
	rels, err := bundle.ExpandGlobs(s.cfg.Home, a.IdentityPaths())
	if err != nil {
		return false
	}
	for _, rel := range rels {
		info, err := os.Stat(filepath.Join(s.cfg.Home, filepath.FromSlash(rel)))
		if err != nil || at.Sub(info.ModTime()) < s.cfg.Debounce {
			return false
		}
	}
	return true
}

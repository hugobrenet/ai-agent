package repository

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const (
	// maxShelfBytes bounds the snapshots kept, a snapshot weighing up to
	// some 10 MiB, most under 1 MiB: past it, the least recently used leave.
	maxShelfBytes = 64 << 20
	// snapshotLifetime is how long a snapshot is kept at least: the turns
	// of a conversation read a repository again without downloading it; the
	// next read after it drops it.
	snapshotLifetime = 30 * time.Minute
	// failureLifetime is how long a read that fails the same way each time
	// is kept, an archive too large or a commit missing: it is not
	// downloaded again meanwhile.
	failureLifetime = 10 * time.Minute
	// maxReads bounds the archives read at once, the others waiting their
	// turn, and maxPendingReads the reads begun or waiting, past which a
	// read is refused; readTimeout bounds a read once it may start, and
	// refsTimeout the read of the refs.
	maxReads        = 2
	maxPendingReads = 8
	readTimeout     = 90 * time.Second
	refsTimeout     = 30 * time.Second
)

// Reading is a repository read at a ref: the commit, the refs the forge
// gives, and the snapshot of the tree.
type Reading struct {
	Location Location
	// Ref is the branch or the tag read, or the commit asked.
	Ref    string
	Commit string
	// DefaultBranch is the branch HEAD points to.
	DefaultBranch string
	// Tags are the newest tags, at most maxTags; TagCount counts them all,
	// and TagsCut tells there were too many to read them all.
	Tags     []string
	TagCount int
	TagsCut  bool
	Snapshot *Snapshot
}

// Shelf reads repositories and keeps their snapshots, one per commit, read
// once while it is kept: maxShelfBytes in all, snapshotLifetime each, and
// the reads that fail the same way each time failureLifetime.
type Shelf struct {
	client *http.Client
	// gitBase serves the git protocol, archiveBase the archives, the
	// tar.gz of <owner>/<name>/tar.gz/<commit>.
	gitBase     string
	archiveBase string
	logf        func(format string, args ...any)
	now         func() time.Time
	reads       chan struct{}
	readTimeout time.Duration

	mu      sync.Mutex
	entries map[string]*entry
	weight  int
	used    uint64
}

// entry is the snapshot of a commit, read once: done closes when the read
// ends. waiters are the reads waiting on it, and cancel stops it: the last
// to leave stops a read nobody waits on any more, begun or not.
type entry struct {
	done     chan struct{}
	waiters  int
	cancel   context.CancelFunc
	snapshot *Snapshot
	err      error
	at       time.Time
	used     uint64
}

// NewShelf makes a shelf reading GitHub with client; logf tells each read.
// The client follows no redirect off the host it reads.
func NewShelf(client *http.Client, logf func(format string, args ...any)) *Shelf {
	return newShelf(client, "https://"+Host, "https://codeload."+Host, logf)
}

func newShelf(client *http.Client, gitBase, archiveBase string, logf func(format string, args ...any)) *Shelf {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	sameHost := *client
	sameHost.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if request.URL.Host != via[0].URL.Host || request.URL.Scheme != via[0].URL.Scheme {
			return fmt.Errorf("redirect to %s refused: a repository is read from %s only", request.URL.Host, via[0].URL.Host)
		}
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		return nil
	}
	return &Shelf{
		client: &sameHost, gitBase: gitBase, archiveBase: archiveBase, logf: logf, now: time.Now,
		reads: make(chan struct{}, maxReads), readTimeout: readTimeout, entries: map[string]*entry{},
	}
}

// Read reads the repository location names, at ref, else at the ref the
// location names, else at its default branch: its refs each time, its
// archive once per commit while it is kept.
func (s *Shelf) Read(ctx context.Context, location Location, ref string) (Reading, error) {
	if ref == "" {
		ref = location.Ref
	}
	refsContext, cancel := context.WithTimeout(ctx, refsTimeout)
	found, err := listRefs(refsContext, s.client, s.gitBase, location, ref)
	cancel()
	if err != nil {
		s.logf("repository: read the refs of %s: %v", location.Repository(), err)
		return Reading{}, err
	}
	name, commit, err := found.resolve(ref)
	if err != nil {
		return Reading{}, err
	}
	snapshot, err := s.snapshot(ctx, location, commit)
	if err != nil {
		return Reading{}, err
	}
	return Reading{
		Location: location, Ref: name, Commit: commit, DefaultBranch: found.head,
		Tags: found.newestTags(), TagCount: len(found.tags), TagsCut: found.cut, Snapshot: snapshot,
	}, nil
}

// snapshot gives the snapshot of a commit, read in the background the first
// time, waited on within ctx; ErrBusy when maxPendingReads are begun or
// waiting.
func (s *Shelf) snapshot(ctx context.Context, location Location, commit string) (*Snapshot, error) {
	key := location.Repository() + "@" + commit
	s.mu.Lock()
	s.used++
	s.sweep()
	current, ok := s.entries[key]
	if !ok {
		if s.pending() >= maxPendingReads {
			s.mu.Unlock()
			return nil, fmt.Errorf("%w: %d repositories are being read, the most at once", ErrBusy, maxPendingReads)
		}
		loadContext, cancel := context.WithCancel(context.Background())
		current = &entry{done: make(chan struct{}), cancel: cancel}
		s.entries[key] = current
		go s.load(loadContext, key, location, commit, current)
	}
	current.used = s.used
	current.waiters++
	s.mu.Unlock()
	select {
	case <-current.done:
		s.mu.Lock()
		current.waiters--
		s.mu.Unlock()
		return current.snapshot, current.err
	case <-ctx.Done():
		s.leave(key, current)
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, ctx.Err())
	}
}

// leave takes a read that stopped waiting out of the waiters of an entry:
// the last one stops the read, and the entry leaves the shelf.
func (s *Shelf) leave(key string, current *entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current.waiters--; current.waiters > 0 || current.ended() {
		return
	}
	current.cancel()
	if s.entries[key] == current {
		delete(s.entries, key)
	}
}

// sweep drops the entries past their lifetime; the caller holds the lock.
func (s *Shelf) sweep() {
	now := s.now()
	for key, e := range s.entries {
		if !e.ended() {
			continue
		}
		if e.err == nil && now.Sub(e.at) >= snapshotLifetime || e.err != nil && now.Sub(e.at) >= failureLifetime {
			s.drop(key, e)
		}
	}
}

// pending counts the reads begun or waiting; the caller holds the lock.
func (s *Shelf) pending() int {
	count := 0
	for _, e := range s.entries {
		if !e.ended() {
			count++
		}
	}
	return count
}

// load reads the archive of a commit once a place among the maxReads is
// free, within ctx, which the last read waiting cancels, and within
// readTimeout from then; then keeps it, the least recently used snapshots
// leaving past maxShelfBytes. A read that fails the same way each time is
// kept failureLifetime; another failure leaves at once, asked again by the
// next read.
func (s *Shelf) load(ctx context.Context, key string, location Location, commit string, current *entry) {
	defer current.cancel()
	began := s.now()
	select {
	case s.reads <- struct{}{}:
	case <-ctx.Done():
		s.finish(key, location, commit, current, nil, fmt.Errorf("%w: the read of %s was abandoned", ErrUnavailable, location.Repository()), began)
		return
	}
	defer func() { <-s.reads }()
	readContext, cancel := context.WithTimeout(ctx, s.readTimeout)
	defer cancel()
	link := s.archiveBase + "/" + location.Owner + "/" + location.Name + "/tar.gz/" + commit
	snapshot, err := readArchive(readContext, s.client, link, location.Repository())
	switch {
	case err == nil || errors.Is(err, ErrTooLarge):
	case ctx.Err() != nil:
		err = fmt.Errorf("%w: the read of %s was abandoned", ErrUnavailable, location.Repository())
	case readContext.Err() != nil:
		err = fmt.Errorf("%w: the read of %s took more than %s", ErrUnavailable, location.Repository(), s.readTimeout)
	}
	s.finish(key, location, commit, current, snapshot, err, began)
}

// finish records the end of the read of an entry, then tells the reads
// waiting on it.
func (s *Shelf) finish(key string, location Location, commit string, current *entry, snapshot *Snapshot, err error, began time.Time) {
	ended := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	// The shelf is in order before the readers waiting are told: done
	// closes last.
	defer close(current.done)
	current.snapshot, current.err, current.at = snapshot, err, ended
	if err != nil {
		s.logf("repository: read %s at %s: %v", location.Repository(), commit, err)
		if s.entries[key] == current && !errors.Is(err, ErrTooLarge) && !errors.Is(err, ErrUnknownRef) {
			delete(s.entries, key)
		}
		return
	}
	s.weight += snapshot.Weight()
	s.logf("repository: %s read at %s, %d files, %s kept, in %s", location.Repository(), commit, snapshot.Files(), ByteSize(int64(snapshot.Weight())), ended.Sub(began).Round(time.Millisecond))
	for s.weight > maxShelfBytes {
		oldest := ""
		for k, e := range s.entries {
			if k == key || !e.ended() || e.err != nil {
				continue
			}
			if oldest == "" || e.used < s.entries[oldest].used {
				oldest = k
			}
		}
		if oldest == "" {
			break
		}
		s.drop(oldest, s.entries[oldest])
	}
}

// drop takes an entry read off the shelf; the caller holds the lock.
func (s *Shelf) drop(key string, e *entry) {
	delete(s.entries, key)
	if e.snapshot != nil {
		s.weight -= e.snapshot.Weight()
	}
}

// ended tells whether the read of an entry ended.
func (e *entry) ended() bool {
	select {
	case <-e.done:
		return true
	default:
		return false
	}
}

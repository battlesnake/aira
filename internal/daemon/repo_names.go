package daemon

import (
	"sync"
	"time"

	"aira/internal/runner"
)

const (
	// repoNameTTL is how long one answer stands before the directory is asked
	// again (it can become a repository, or a failed git can recover).
	repoNameTTL = time.Minute
	// repoNameMaxDirs bounds the cache; past it the cache starts again.
	repoNameMaxDirs = 1024
)

type repoNameEntry struct {
	repo, name string
	known      bool
	at         time.Time
	pending    bool
}

// repoNameCache gives a listing the repository of each job's directory
// (AIRA-434) without ever making the listing wait for git: a directory not yet
// known is queued for one background worker, and its rows say "repo" is
// unevaluated until a later listing. An answer that has expired is still used
// while the worker asks again. The zero value is ready.
type repoNameCache struct {
	mu      sync.Mutex
	dirs    map[string]repoNameEntry
	queue   []string
	working bool
	// resolve is runner.RepoIdentityAndName, or a test's.
	resolve func(cwd string) (id, name string, ok bool)
}

func (c *repoNameCache) apply(records []runner.ConfineRecord) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dirs == nil || len(c.dirs) > repoNameMaxDirs {
		c.dirs, c.queue = map[string]repoNameEntry{}, nil
	}
	now := time.Now()
	for i := range records {
		record := &records[i]
		var entry repoNameEntry
		if record.Cwd != nil {
			entry = c.dirs[*record.Cwd]
			if !entry.pending && now.Sub(entry.at) > repoNameTTL {
				entry.pending = true
				c.dirs[*record.Cwd] = entry
				c.queue = append(c.queue, *record.Cwd)
			}
		}
		if !entry.known {
			record.UnevaluatedFields = append(record.UnevaluatedFields, "repo")
			continue
		}
		record.Repo, record.RepoName = &entry.repo, &entry.name
	}
	if len(c.queue) > 0 && !c.working {
		c.working = true
		go c.work()
	}
}

// work asks git about one directory at a time, outside the lock, and ends when
// the queue is empty.
func (c *repoNameCache) work() {
	resolve := c.resolve
	if resolve == nil {
		resolve = runner.RepoIdentityAndName
	}
	for {
		c.mu.Lock()
		if len(c.queue) == 0 {
			c.working = false
			c.mu.Unlock()
			return
		}
		cwd := c.queue[0]
		c.queue = c.queue[1:]
		c.mu.Unlock()
		repo, name, ok := resolve(cwd)
		c.mu.Lock()
		entry := c.dirs[cwd]
		if ok {
			entry.repo, entry.name, entry.known = repo, name, true
		}
		entry.pending, entry.at = false, time.Now()
		c.dirs[cwd] = entry
		c.mu.Unlock()
	}
}

package fsquota

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
)

// Project IDs are allocated from a reserved window well above the small IDs
// operators assign by hand in /etc/projects, so Lantern never adopts or
// clobbers an unrelated project's quota.
const (
	projIDBase uint32 = 1 << 30
	projIDSpan uint32 = 1 << 20
)

// idMapFile lives in the quota root and records which directory owns which
// project ID. It is the source of truth across daemon restarts.
const idMapFile = ".lantern-projids.json"

// idMap maps directories (relative to the quota root) to project IDs. IDs are
// derived from a hash of the path so they are stable and easy to correlate
// with `xfs_quota -x -c report`; collisions probe linearly to the next free ID.
// idMap is not safe for concurrent use; XFS serialises access.
type idMap struct {
	file string
	ids  map[string]uint32
	used map[uint32]string
}

type idMapJSON struct {
	Version int               `json:"version"`
	IDs     map[string]uint32 `json:"ids"`
}

func loadIDMap(file string) (*idMap, error) {
	m := &idMap{file: file, ids: map[string]uint32{}, used: map[uint32]string{}}
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read project id map: %w", err)
	}
	var doc idMapJSON
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse project id map %s: %w", file, err)
	}
	for rel, id := range doc.IDs {
		if other, dup := m.used[id]; dup {
			return nil, fmt.Errorf("project id map %s: id %d assigned to both %q and %q", file, id, other, rel)
		}
		m.ids[rel] = id
		m.used[id] = rel
	}
	return m, nil
}

// save writes the map atomically so a crash never leaves a torn file.
func (m *idMap) save() error {
	data, err := json.MarshalIndent(idMapJSON{Version: 1, IDs: m.ids}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(m.file), filepath.Base(m.file)+".tmp*")
	if err != nil {
		return fmt.Errorf("write project id map: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return fmt.Errorf("write project id map: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("write project id map: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write project id map: %w", err)
	}
	if err := os.Rename(tmp.Name(), m.file); err != nil {
		return fmt.Errorf("write project id map: %w", err)
	}
	return nil
}

func (m *idMap) lookup(rel string) (uint32, bool) {
	id, ok := m.ids[rel]
	return id, ok
}

// assign returns rel's project ID, allocating one if needed. inUse reports
// whether the filesystem already charges blocks or inodes to an ID we have
// not recorded (e.g. left behind by a crash or set by another tool); such IDs
// are skipped rather than silently shared.
func (m *idMap) assign(rel string, inUse func(uint32) (bool, error)) (uint32, error) {
	if id, ok := m.ids[rel]; ok {
		return id, nil
	}
	start := projIDBase + hashPath(rel)%projIDSpan
	for i := uint32(0); i < projIDSpan; i++ {
		id := projIDBase + (start-projIDBase+i)%projIDSpan
		if _, taken := m.used[id]; taken {
			continue
		}
		busy, err := inUse(id)
		if err != nil {
			return 0, fmt.Errorf("probe project id %d: %w", id, err)
		}
		if busy {
			continue
		}
		m.ids[rel] = id
		m.used[id] = rel
		return id, nil
	}
	return 0, errors.New("no free project ids in the reserved range")
}

func (m *idMap) release(rel string) {
	if id, ok := m.ids[rel]; ok {
		delete(m.ids, rel)
		delete(m.used, id)
	}
}

func hashPath(rel string) uint32 {
	h := fnv.New32a()
	h.Write([]byte(rel))
	return h.Sum32()
}

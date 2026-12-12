package executor

import (
	"maps"
	"strings"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
)

// A file tool knows what it wrote. A shell can change any writable mount.
// Either closes this pass before another tool can invalidate its evidence.
type memoryCheck struct {
	use    domain.ID
	stores []string
	file   *toolset.MemoryWrite
}

func checkMemoryWrite(u toolUse, res toolset.Result, mounts []memoryRef, archived map[string]bool) *memoryCheck {
	if res.IsError || (res.MemoryWrite == nil && u.name != "bash") {
		return nil
	}
	check := &memoryCheck{use: u.id, file: res.MemoryWrite}
	for _, m := range mounts {
		if m.Access == "read_only" || archived[m.MemoryStoreID] {
			continue
		}
		if check.file != nil && !strings.HasPrefix(check.file.Path, m.MountPath+"/") {
			continue
		}
		check.stores = append(check.stores, m.MemoryStoreID)
	}
	if len(check.stores) == 0 && check.file == nil {
		return nil
	}
	return check
}

// The new baseline is built under the store lock. Only an accepted push
// or agreement with the head can record the requested content hash.
func (c *memoryCheck) confirmed(ms *memorySync) bool {
	if ms == nil || len(c.stores) == 0 {
		return false
	}
	// memoryMounts orders both lists by store ID. A store omitted during
	// materialization leaves a gap and cannot pass this check.
	confirmed := 0
	for _, st := range ms.stores {
		if confirmed == len(c.stores) {
			break
		}
		if st.ref.MemoryStoreID != c.stores[confirmed] {
			continue
		}
		if st.skipped {
			return false
		}
		if c.file != nil {
			path := strings.TrimPrefix(c.file.Path, st.ref.MountPath)
			if st.local[path] != c.file.SHA256 || st.next.Synced[path] != c.file.SHA256 {
				return false
			}
		} else if st.pullOnly || st.restamp || st.counts.conflict+st.counts.refused+st.counts.withheld > 0 ||
			!maps.Equal(st.local, st.next.Synced) {
			// A pull without a conflict can undo a shell deletion
			// when landing the baseline failed. Require the actual tree.
			return false
		}
		confirmed++
	}
	return confirmed == len(c.stores)
}

// Answer the executed call exactly once, including when its store was
// omitted from the sync or rolled back to a savepoint. Preserve routing.
func (c *memoryCheck) confirm(ms *memorySync, kept []events.NewEvent) error {
	if c == nil || c.confirmed(ms) {
		return nil
	}
	for i := range kept {
		if resultRef(kept[i]) != c.use {
			continue
		}
		ev, err := toolResultEvent(c.use, toolset.Result{IsError: true, Content: "The tool ran, but its memory changes could not be confirmed in the store. Other effects may have occurred. Check the store before retrying."})
		if err != nil {
			return err
		}
		kept[i].Payload = ev.Payload
		break
	}
	return nil
}

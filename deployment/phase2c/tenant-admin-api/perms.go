package main

// Phase 2k — ownership + mode for the recording/media tree.
//
// FreeSWITCH runs inside its container as uid=999 gid=999 (user "freeswitch").
// tenant-admin-api runs as root. Before 2k, tenant_<id> dirs that the admin
// API materialised (via media upload or recording-dir scan) were owned by
// root:root with mode 0775 — so FS could not create its per-day subdir via
// record_session and recordings came out empty on disk even though the
// dialplan logged a successful set/record_session.
//
// The helper here enforces 0770 + fsUID:fsGID (default 999:999, overridable
// via FS_UID / FS_GID) on every directory this binary creates in the
// recording tree. ensureRecordingTree() also walks the tree at startup (and
// on-demand before enabling recording for a tenant) and repairs anything
// with the wrong owner / mode.
//
// CAP_CHOWN is a prerequisite. docker run --cap-add CHOWN adds it; inside
// the container we are root which already carries CHOWN unless the caps set
// was explicitly stripped — the container runtime for tenant-admin-api
// starts with CAP_NET_ADMIN (for wg) and inherits CAP_CHOWN as well.

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"
)

const (
	defaultFSUID = 999
	defaultFSGID = 999
	dirMode      = 0o770
	fileMode     = 0o660
)

func fsOwner() (int, int) {
	uid := defaultFSUID
	gid := defaultFSGID
	if v := os.Getenv("FS_UID"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			uid = n
		}
	}
	if v := os.Getenv("FS_GID"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			gid = n
		}
	}
	return uid, gid
}

// mkdirForFS does os.MkdirAll with 0o770 then chown's every component it
// just created (or any pre-existing component whose owner is not fsUID/gid)
// to the FS user. Safe to call concurrently.
func mkdirForFS(dir string) error {
	if dir == "" {
		return errors.New("empty dir")
	}
	uid, gid := fsOwner()
	// Walk up to find missing components so we only chown what we create.
	// Simpler: just MkdirAll then chown the leaf chain up to the recording
	// root. Idempotent: already-correct dirs are a no-op.
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	root := recordingRoot()
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "." || rel == "" {
		return chownIfNeeded(dir, uid, gid)
	}
	// Chown root first so FS can traverse.
	if err := chownIfNeeded(root, uid, gid); err != nil {
		log.Printf("chown root %s: %v", root, err)
	}
	// Then each descendant.
	cur := root
	for _, part := range splitRel(rel) {
		cur = filepath.Join(cur, part)
		if err := chownIfNeeded(cur, uid, gid); err != nil {
			log.Printf("chown %s: %v", cur, err)
		}
		if err := chmodIfNeeded(cur, dirMode); err != nil {
			log.Printf("chmod %s: %v", cur, err)
		}
	}
	return nil
}

func splitRel(rel string) []string {
	if rel == "" {
		return nil
	}
	var parts []string
	for rel != "" && rel != "." && rel != string(filepath.Separator) {
		dir, last := filepath.Split(rel)
		parts = append([]string{last}, parts...)
		rel = filepath.Clean(dir)
		if rel == "/" {
			break
		}
	}
	return parts
}

func chownIfNeeded(path string, uid, gid int) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return os.Chown(path, uid, gid)
	}
	if int(sys.Uid) == uid && int(sys.Gid) == gid {
		return nil
	}
	return os.Chown(path, uid, gid)
}

func chmodIfNeeded(path string, mode os.FileMode) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st.Mode().Perm() == mode {
		return nil
	}
	return os.Chmod(path, mode)
}

// ensureRecordingTree walks the recording root and rewrites owner/mode on
// anything that drifted (root-owned legacy dirs, 0755 tenant dirs, etc).
// Called from main() at startup and from the tenant-create / enable flows.
// Fail-soft: logs and continues on any error.
var repairMu sync.Mutex

func (s *server) ensureRecordingTree() {
	repairMu.Lock()
	defer repairMu.Unlock()
	root := recordingRoot()
	if err := mkdirForFS(root); err != nil {
		log.Printf("ensureRecordingTree: mkdir root: %v", err)
		return
	}
	uid, gid := fsOwner()
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil {
			return nil
		}
		sys, _ := info.Sys().(*syscall.Stat_t)
		needChown := sys == nil || int(sys.Uid) != uid || int(sys.Gid) != gid
		needChmod := info.Mode().Perm() != dirMode
		if needChown {
			if err := os.Chown(p, uid, gid); err != nil {
				log.Printf("repair chown %s: %v", p, err)
			}
		}
		if needChmod {
			if err := os.Chmod(p, dirMode); err != nil {
				log.Printf("repair chmod %s: %v", p, err)
			}
		}
		return nil
	})
}

// ensureTenantRecordingDir makes sure tenant_<id> exists with the right
// owner/mode. Called before enabling recording for a tenant and whenever
// a new tenant row is created.
func (s *server) ensureTenantRecordingDir(tenantID int) error {
	return mkdirForFS(tenantRecordingDir(tenantID))
}

// recordingTreeRepair re-runs ensureRecordingTree periodically so a dir
// FS created with a wrong default umask, or any legacy dir restored from
// backup, drifts back to the right owner within an hour.
func (s *server) recordingTreeRepair(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.ensureRecordingTree()
	}
}

package main

// A host timer (pbx-apply-dialplan, cron every minute) restarts custompbx-host when this marker exists
// and no call is active, because custompbx caches directory + dialplan from the DB at start-up. The API
// container only has to touch the marker file in the bind-mounted /var/lib/pbx-apply.

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

var applyActions = []string{"template.", "ext.", "did.assign_inbound"}

func needsApply(action string) bool {
	for _, p := range applyActions {
		if strings.HasPrefix(action, p) {
			return true
		}
	}
	return false
}

func markDialplanDirty() {
	dir := envDefault("PBX_APPLY_DIR", "/var/lib/pbx-apply")
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, "dirty"), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644)
}

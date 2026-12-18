package runner

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// jobMarkerVar is set in the environment of every host job step. Processes
// inherit it, including ones that leave the step's process group or daemonize,
// so the runner finds whatever a job left running when it ends. A marker is
// unique (it ends in random bytes), so killing by marker can't hit an
// unrelated process the way killing a recorded, possibly reused PID could.
const jobMarkerVar = "TGP_JOB_MARKER"

// killMarked SIGKILLs the runner user's processes whose jobMarkerVar starts
// with prefix, repeating briefly to catch ones forked meanwhile. Processes
// of other users, and ones that cleared their environment, aren't found.
func killMarked(prefix string) {
	self := os.Getpid()
	for range 10 {
		pids := markedPIDs(prefix)
		n := 0
		for _, pid := range pids {
			if pid != self && pid > 1 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				n++
			}
		}
		if n == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// markedPIDs lists processes whose jobMarkerVar starts with prefix, from
// /proc/<pid>/environ (Linux; readable for the runner user's own processes
// only). Elsewhere it finds none.
func markedPIDs(prefix string) []int { return markedPIDsIn("/proc", prefix) }

// markedPIDsIn reads <proc>/<pid>/environ.
func markedPIDsIn(proc, prefix string) []int {
	entries, err := os.ReadDir(proc)
	if err != nil {
		return nil
	}
	want := []byte(jobMarkerVar + "=" + prefix)
	var pids []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		env, err := os.ReadFile(filepath.Join(proc, e.Name(), "environ"))
		if err != nil {
			continue
		}
		for _, kv := range bytes.Split(env, []byte{0}) {
			if bytes.HasPrefix(kv, want) {
				pids = append(pids, pid)
				break
			}
		}
	}
	return pids
}

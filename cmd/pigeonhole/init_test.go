package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

// Twenty-five fresh processes on a brand-new HOME, all joining at once. Each
// used to be a candidate for SQLITE_BUSY on its first statement; the init lock
// and the open retry make them all succeed. Repeated, because the race is
// timing: every round is a new HOME.
func TestParallelFirstJoinsOnFreshHome(t *testing.T) {
	f := newFx(t)
	const procs, rounds = 25, 6
	repos := make([]string, procs)
	for i := range repos {
		repos[i] = f.repo(fmt.Sprintf("r%02d", i))
	}
	for round := 0; round < rounds; round++ {
		home := filepath.Join(f.root, fmt.Sprintf("fresh%d", round))
		if err := os.MkdirAll(home, 0o755); err != nil {
			t.Fatal(err)
		}
		cmds := make([]*exec.Cmd, procs)
		outs := make([]*bytes.Buffer, procs)
		for i := range cmds {
			cmd := exec.Command(binary, "join")
			cmd.Dir = repos[i]
			cmd.Env = append(append([]string{}, f.env...), "HOME="+home, "PWD="+repos[i])
			outs[i] = &bytes.Buffer{}
			cmd.Stdout, cmd.Stderr = outs[i], outs[i]
			cmds[i] = cmd
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range cmds {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				if err := cmds[i].Run(); err != nil {
					t.Errorf("round %d, process %d: %v\n%s", round, i, err, outs[i])
				}
			}(i)
		}
		close(start)
		wg.Wait()
		db, err := sql.Open("sqlite", "file:"+filepath.Join(home, ".pigeonhole", "pigeonhole.db")+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		var n int
		db.QueryRow(`SELECT count(*) FROM agents`).Scan(&n)
		db.Close()
		if n != procs {
			t.Fatalf("round %d: %d mailboxes, want %d", round, n, procs)
		}
	}
}

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

const childArgs = "WAXBIN_TEST_CHILD_ARGS"

// TestChildProcess is no test of its own: started by childCommand, it is the program itself.
func TestChildProcess(t *testing.T) {
	args := os.Getenv(childArgs)
	if args == "" {
		t.Skip("run by the tests that start the program")
	}
	os.Args = append([]string{"waxbin"}, strings.Split(args, "\n")...)
	main()
	os.Exit(exitOK)
}

// childCommand is the program run with args as a process of its own, for a test to interrupt.
func childCommand(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no way to send another process an interrupt")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestChildProcess$")
	cmd.Env = append(os.Environ(), childArgs+"="+strings.Join(args, "\n"))
	return cmd
}

// TestAnInterruptStopsACommandInGoodOrder: a Ctrl-C while a command waits on a service cancels
// what it is doing rather than killing the process under it, so its job ends as canceled and the
// program with the exit code of a cancel.
func TestAnInterruptStopsACommandInGoodOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	asked := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case asked <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	root, dir := t.TempDir(), t.TempDir()
	db, cfg := filepath.Join(dir, "catalog.db"), filepath.Join(dir, "waxbin.json")
	if err := os.WriteFile(filepath.Join(root, "song.mp3"), testaudio.BuildMP3("Song", "Alpha", "One", 1), 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{"enrichment": map[string]any{"contact": "test@example.com", "musicbrainz_base_url": srv.URL}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	opts := waxbin.Options{DBPath: db, Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}}}
	lib, err := openSeeded(t, ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatal(err)
	}
	if err := lib.Close(); err != nil {
		t.Fatal(err)
	}

	cmd := childCommand(t, "--config", cfg, "--db", db, "--root", root+":managed:waxbin-native", "enrich", "--phase", "artist")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-asked:
	case <-time.After(time.Minute):
		t.Fatal("the service was never asked")
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != exitCanceled {
		t.Errorf("exit = %v, want %d", cmd.ProcessState, exitCanceled)
	}
	if lib, err = openSeeded(t, ctx, opts); err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	jobs, err := lib.Jobs(ctx, 1)
	if err != nil || len(jobs) != 1 || jobs[0].Kind != "enrich" || jobs[0].State != model.JobCanceled {
		t.Errorf("the last job = %+v (err %v), want the enrichment canceled", jobs, err)
	}
}

// TestASecondInterruptQuits: a command that cannot stop, here for reading its input, says at the
// first Ctrl-C that a second quits it at once, and that one does.
func TestASecondInterruptQuits(t *testing.T) {
	t.Parallel()
	cmd := childCommand(t, "--db", filepath.Join(t.TempDir(), "catalog.db"), "edit", "--batch", "-")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	said, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// More than a pipe holds, so all of it is written only once the command reads.
	if _, err := io.WriteString(in, strings.Repeat(" ", 1<<20)); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(said).ReadString('\n')
	if err != nil || !strings.Contains(line, "again") {
		t.Fatalf("said %q (err %v), want how to quit at once", line, err)
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != -1 {
		t.Errorf("exit = %v, want the process ended by the signal", cmd.ProcessState)
	}
}

// TestACanceledLookupExitsAsACancel: wherever a Ctrl-C lands, the exit code is a cancel's, though
// a lookup it cut off reads as an I/O error. A service that timed out is no cancel.
func TestACanceledLookupExitsAsACancel(t *testing.T) {
	t.Parallel()
	for err, want := range map[error]int{context.Canceled: exitCanceled, context.DeadlineExceeded: exitIO} {
		if got := exitCodeFor(waxerr.Wrap(waxerr.CodeIO, "store.Libraries", err)); got != want {
			t.Errorf("%v: exit code %d, want %d", err, got, want)
		}
	}
}

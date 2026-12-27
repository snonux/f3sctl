package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.buetow.org/f3sctl/internal"
	"git.buetow.org/f3sctl/internal/coordination"
)

const jobHelperEnv = "F3SCTL_TEST_JOB_CHILD"

// Manager.spawn re-execs the current binary with production argv. In the
// child, enter the real executable before the test runner can parse argv.
func TestMain(m *testing.M) {
	if os.Getenv(jobHelperEnv) == "1" {
		if os.Getenv("GATEWAY_INTERFACE") != "" {
			fmt.Fprintln(os.Stderr, "job child inherited CGI mode")
			os.Exit(1)
		}
		main()
		return
	}
	m.Run()
}

func TestDetachedJob(t *testing.T) {
	// Keep the config fallback and inherited job state separate from the
	// manager's directory so only a correct handoff can finish the job.
	fallback := t.TempDir()
	configPath := filepath.Join(fallback, "config.json")
	if err := os.WriteFile(configPath, fmt.Appendf(nil, `{"state_dir":%q}`, fallback), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("F3SCTL_CONFIG", configPath)
	t.Setenv(coordination.JobDirEnv, fallback)
	t.Setenv(coordination.JobIDEnv, "old-job")
	t.Setenv("GATEWAY_INTERFACE", "CGI/1.1")
	t.Setenv(jobHelperEnv, "1")

	for _, tc := range []struct {
		verb    string
		state   coordination.JobState
		rc      int
		message string
		output  string
	}{
		{"version", coordination.JobDone, 0, "", "f3sctl " + internal.Version},
		{"invalid-verb", coordination.JobFailed, 1, `unknown command "invalid-verb"`, `job failed: unknown command "invalid-verb"`},
	} {
		t.Run(tc.verb, func(t *testing.T) {
			dir := t.TempDir()
			manager := coordination.NewManager(dir, 0, 0)
			accepted, err := manager.Start(tc.verb, []string{"job-run", tc.verb})
			if err != nil {
				t.Fatal(err)
			}
			if accepted.ID == "" || accepted.State != coordination.JobRunning {
				t.Fatalf("expected a running job with an ID, got %+v", accepted)
			}

			deadline := time.Now().Add(5 * time.Second)
			job := manager.Read()
			for job != nil && job.State == coordination.JobRunning && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
				job = manager.Read()
			}
			log, err := os.ReadFile(filepath.Join(dir, "job.log"))
			if job == nil || job.ID != accepted.ID || job.State != tc.state || job.Finished == "" ||
				job.RC == nil || *job.RC != tc.rc || job.Error != tc.message {
				t.Errorf("want job %s %s with rc %d, got %+v\njob.log: %s", accepted.ID, tc.state, tc.rc, job, log)
			}
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(log), tc.output+"\n") {
				t.Errorf("job.log = %q, want line %q", log, tc.output)
			}
		})
	}
}

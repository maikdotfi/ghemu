package ghemu

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// Runner runs one step of a job: a `run:` that starts sofa. It returns the
// step's exit code; non-zero fails the job. When ctx is cancelled (the run
// was cancelled or deleted, or the job timed out) it must stop the step's
// processes and return. Calls for different jobs run concurrently.
type Runner func(ctx context.Context, job Job) int

// Job is one step a Runner runs.
type Job struct {
	Repo     string // "owner/name"
	RunID    int64
	JobID    int64
	Workflow string // .github/workflows/sofa-step.yml
	Name     string // the job's name
	Step     string // the step's name, such as "Run sofa record"
	// Command is the step's run:, with its ${{ }} expressions evaluated.
	Command string
	// Env is the job's environment: GITHUB_* (GITHUB_EVENT_PATH,
	// GITHUB_RUN_ID, GITHUB_REPOSITORY, GITHUB_TOKEN, ...), RUNNER_TEMP,
	// and the workflow's, job's and step's env:, evaluated.
	Env []string
	// Dir is the job's workspace (GITHUB_WORKSPACE), an empty directory.
	Dir string
	// Log receives the step's output, which ghemu serves as the step's log
	// (GET .../actions/runs/{id}/logs, gh run view --log).
	Log io.Writer
}

// ExecRunner returns a Runner that runs each step as GitHub's runner does,
// with `bash -e -c`, in the job's workspace and environment, with the sofa
// binary at sofa on PATH as `sofa` (and the PATH ghemu was started with
// after it). Step output goes to out, if not nil. A cancelled step's whole
// process group is killed.
func ExecRunner(sofa string, out io.Writer) (Runner, error) {
	abs, err := filepath.Abs(sofa)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(abs); err != nil {
		return nil, err
	}
	bin, err := os.MkdirTemp("", "ghemu-bin-")
	if err != nil {
		return nil, err
	}
	if err := os.Symlink(abs, filepath.Join(bin, "sofa")); err != nil {
		return nil, err
	}
	path := bin + string(os.PathListSeparator) + os.Getenv("PATH")
	return func(ctx context.Context, job Job) int {
		cmd := exec.CommandContext(ctx, "bash", "-e", "-c", job.Command)
		cmd.Dir = job.Dir
		cmd.Env = append(append([]string{"HOME=" + os.Getenv("HOME")}, job.Env...), "PATH="+path)
		var w io.Writer = io.Discard
		switch {
		case out != nil && job.Log != nil:
			w = io.MultiWriter(out, job.Log)
		case out != nil:
			w = out
		case job.Log != nil:
			w = job.Log
		}
		cmd.Stdout, cmd.Stderr = w, w
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		cmd.WaitDelay = 5 * time.Second
		err := cmd.Run()
		var ee *exec.ExitError
		switch {
		case err == nil:
			return 0
		case errors.As(err, &ee) && ee.ExitCode() >= 0:
			return ee.ExitCode()
		}
		return 1
	}, nil
}

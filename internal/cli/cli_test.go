package cli

import (
	"context"
	"errors"
	"flag"
	"strings"
	"testing"

	"github.com/cli/go-gh/v2/pkg/repository"
)

func currentRepo() (repository.Repository, error) {
	return repository.Repository{Host: "github.com", Owner: "me", Name: "here"}, nil
}

func noRepo() (repository.Repository, error) {
	return repository.Repository{}, errors.New("not a git repository")
}

func TestParseArgs(t *testing.T) {
	// repository.Parse takes the host for OWNER/NAME from GH_HOST or the
	// user's gh config; pin it so results do not depend on the machine.
	t.Setenv("GH_HOST", "github.com")

	tests := []struct {
		name    string
		args    []string
		want    Options
		wantErr string
	}{
		{
			name: "defaults leave the repository to be resolved",
			want: Options{Days: 30},
		},
		{
			name: "all flags",
			args: []string{"--repo", "octo/widgets", "--days", "7", "--workflow", "ci.yml", "--json", "--refresh"},
			want: Options{
				Repo:     repository.Repository{Host: "github.com", Owner: "octo", Name: "widgets"},
				Days:     7,
				Workflow: "ci.yml",
				JSON:     true,
				Refresh:  true,
			},
		},
		{
			name: "short repo flag with host",
			args: []string{"-R", "ghe.example.com/octo/widgets"},
			want: Options{
				Repo: repository.Repository{Host: "ghe.example.com", Owner: "octo", Name: "widgets"},
				Days: 30,
			},
		},
		{
			name:    "invalid repo",
			args:    []string{"--repo", "nope"},
			wantErr: "invalid --repo",
		},
		{
			name:    "days too small",
			args:    []string{"--days", "0"},
			wantErr: "--days must be between 1 and 400",
		},
		{
			name:    "days too large",
			args:    []string{"--days", "401"},
			wantErr: "--days must be between 1 and 400",
		},
		{
			name:    "positional argument",
			args:    []string{"extra"},
			wantErr: `unexpected argument "extra"`,
		},
		{
			name:    "unknown flag",
			args:    []string{"--nope"},
			wantErr: "flag provided but not defined",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseArgs(tt.args)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("parseArgs() error = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseArgs() unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("parseArgs() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestParseArgsHelp(t *testing.T) {
	for _, arg := range []string{"-h", "--help"} {
		if _, err := parseArgs([]string{arg}); !errors.Is(err, flag.ErrHelp) {
			t.Errorf("parseArgs(%s) error = %v, want flag.ErrHelp", arg, err)
		}
	}
}

func TestRunExitCodesAndOutput(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		resolve    func() (repository.Repository, error)
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{
			name:       "help goes to stdout",
			args:       []string{"--help"},
			resolve:    currentRepo,
			wantCode:   ExitOK,
			wantStdout: "Usage:",
		},
		{
			name:       "usage error",
			args:       []string{"--nope"},
			resolve:    currentRepo,
			wantCode:   ExitUsage,
			wantStderr: "gh flaky: flag provided but not defined: -nope\nRun 'gh flaky --help' for usage.\n",
		},
		{
			name:       "repository cannot be determined",
			resolve:    noRepo,
			wantCode:   ExitError,
			wantStderr: "gh flaky: could not determine the repository, use --repo: not a git repository\n",
		},
		{
			name:       "current repository is used without --repo",
			resolve:    currentRepo,
			wantCode:   ExitOK,
			wantStdout: "No flaky jobs in me/here, ",
		},
		{
			name:       "--repo skips repository detection",
			args:       []string{"--repo", "ghe.example.com/octo/widgets"},
			resolve:    noRepo,
			wantCode:   ExitOK,
			wantStdout: "No flaky jobs in octo/widgets, ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			d := testDeps(t, &fakeAPI{})
			d.resolveRepo = tt.resolve
			d.stdoutTTY = true
			code := runWith(context.Background(), tt.args, &stdout, &stderr, d)
			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d", code, tt.wantCode)
			}
			if !strings.Contains(stdout.String(), tt.wantStdout) {
				t.Errorf("stdout = %q, want it to contain %q", stdout.String(), tt.wantStdout)
			}
			// stderr is compared exactly so a message printed twice fails.
			if stderr.String() != tt.wantStderr {
				t.Errorf("stderr = %q, want %q", stderr.String(), tt.wantStderr)
			}
		})
	}
}

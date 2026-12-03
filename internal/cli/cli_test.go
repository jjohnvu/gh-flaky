package cli

import (
	"errors"
	"flag"
	"io"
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
	tests := []struct {
		name    string
		args    []string
		resolve resolveRepoFunc
		want    Options
		wantErr string
	}{
		{
			name:    "defaults to current repo and 30 days",
			resolve: currentRepo,
			want: Options{
				Repo: repository.Repository{Host: "github.com", Owner: "me", Name: "here"},
				Days: 30,
			},
		},
		{
			name:    "all flags",
			args:    []string{"--repo", "octo/widgets", "--days", "7", "--workflow", "ci.yml", "--json", "--refresh"},
			resolve: noRepo,
			want: Options{
				Repo:     repository.Repository{Host: "github.com", Owner: "octo", Name: "widgets"},
				Days:     7,
				Workflow: "ci.yml",
				JSON:     true,
				Refresh:  true,
			},
		},
		{
			name:    "short repo flag with host",
			args:    []string{"-R", "ghe.example.com/octo/widgets"},
			resolve: noRepo,
			want: Options{
				Repo: repository.Repository{Host: "ghe.example.com", Owner: "octo", Name: "widgets"},
				Days: 30,
			},
		},
		{
			name:    "no repo and not in a repository",
			resolve: noRepo,
			wantErr: "could not determine the repository",
		},
		{
			name:    "invalid repo",
			args:    []string{"--repo", "nope"},
			resolve: currentRepo,
			wantErr: "invalid --repo",
		},
		{
			name:    "days too small",
			args:    []string{"--days", "0"},
			resolve: currentRepo,
			wantErr: "--days must be between 1 and 400",
		},
		{
			name:    "days too large",
			args:    []string{"--days", "401"},
			resolve: currentRepo,
			wantErr: "--days must be between 1 and 400",
		},
		{
			name:    "positional argument",
			args:    []string{"extra"},
			resolve: currentRepo,
			wantErr: `unexpected argument "extra"`,
		},
		{
			name:    "unknown flag",
			args:    []string{"--nope"},
			resolve: currentRepo,
			wantErr: "flag provided but not defined",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseArgs(tt.args, io.Discard, tt.resolve)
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
	var out strings.Builder
	_, err := parseArgs([]string{"--help"}, &out, currentRepo)
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("parseArgs(--help) error = %v, want flag.ErrHelp", err)
	}
	if !strings.Contains(out.String(), "Usage:") {
		t.Errorf("help output missing usage text:\n%s", out.String())
	}
}

package main

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

type workflowStep struct {
	If              string            `json:"if"`
	Uses            string            `json:"uses"`
	Run             string            `json:"run"`
	Env             map[string]string `json:"env"`
	ContinueOnError any               `json:"continue-on-error"`
}

type workflowJob struct {
	Name            string         `json:"name"`
	If              string         `json:"if"`
	Needs           []string       `json:"needs"`
	ContinueOnError any            `json:"continue-on-error"`
	Steps           []workflowStep `json:"steps"`
}

func readVerifyJobs(t *testing.T) map[string]workflowJob {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "verify.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]workflowJob `json:"jobs"`
	}
	if err := yaml.Unmarshal(b, &workflow); err != nil {
		t.Fatal(err)
	}
	return workflow.Jobs
}

// The merge rules read one check run, "verify": it must wait for every other
// job and be green only when each of them succeeded.
func TestVerifyJobNeedsEveryJobToSucceed(t *testing.T) {
	t.Parallel()
	const ready = "github.event_name != 'pull_request' || !github.event.pull_request.draft"
	jobs := readVerifyJobs(t)
	final := jobs["verify"]
	for name, job := range jobs {
		want := ready
		if name == "verify" {
			want = "always() && (" + ready + ")"
		}
		if job.If != want {
			t.Errorf("job %s: if is %q, want %q", name, job.If, want)
		}
		if job.Name != "" {
			t.Errorf("job %s has the display name %q: its check run must carry the job id", name, job.Name)
		}
		if job.ContinueOnError != nil || slices.ContainsFunc(job.Steps, func(s workflowStep) bool { return s.ContinueOnError != nil }) {
			t.Errorf("job %s hides a failure with continue-on-error", name)
		}
	}
	delete(jobs, "verify")
	others := slices.Sorted(maps.Keys(jobs))
	if needs := slices.Sorted(slices.Values(final.Needs)); len(others) == 0 || !slices.Equal(needs, others) {
		t.Fatalf("verify needs %v, want every other job %v", needs, others)
	}
	if len(final.Steps) != 1 || final.Steps[0].If != "" || final.Steps[0].Env["RESULTS"] != "${{ join(needs.*.result, ' ') }}" {
		t.Fatalf("verify must be one unconditional step that reads the result of every job: %+v", final.Steps)
	}

	if runtime.GOOS == "windows" && os.Getenv("MSYSTEM") == "" {
		t.Skip("outside Git Bash, bash can be the one of WSL, which does not receive RESULTS; CI runs this part")
	}
	passes := func(results []string) bool {
		cmd := exec.CommandContext(t.Context(), "bash", "-e", "-c", final.Steps[0].Run) //nolint:gosec // the repository's own workflow step
		cmd.Env = append(os.Environ(), "RESULTS="+strings.Join(results, " "))
		return cmd.Run() == nil
	}
	green := slices.Repeat([]string{"success"}, len(others))
	if !passes(green) {
		t.Errorf("verify refuses %v", green)
	}
	if passes(nil) || passes(green[1:]) {
		t.Error("verify passes with the result of a job missing")
	}
	for i := range green {
		for _, result := range []string{"failure", "cancelled", "skipped", ""} {
			results := slices.Clone(green)
			results[i] = result
			if passes(results) {
				t.Errorf("verify passes with %q", results)
			}
		}
	}
}

// The jobs share the checks of make verify: each one runs in exactly one job,
// by a whole known command, and no condition can skip it in a green job.
func TestVerifyJobsRunEveryCheckOnce(t *testing.T) {
	t.Parallel()
	makefile, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	full := regexp.MustCompile(`(?m)^FULL_CHECKS := (.+)$`).FindStringSubmatch(string(makefile))
	if full == nil {
		t.Fatal("the Makefile has no FULL_CHECKS")
	}
	want := append(strings.Fields(full[1]), "fast", "journeys", "gitleaks")

	target := regexp.MustCompile(`^make (?:fast|verify-after-fast FULL_CHECKS="([^"]+)") TIMINGS_FILE="\$GITHUB_STEP_SUMMARY"$`)
	exit := regexp.MustCompile(`(?m)\bexit( 0)?\s*$`)
	var got []string
	for name, job := range readVerifyJobs(t) {
		for _, step := range job.Steps {
			action, _, _ := strings.Cut(step.Uses, "@")
			wantIf := ""
			switch action {
			case "gitleaks/gitleaks-action":
				got = append(got, "gitleaks")
				wantIf = "${{ !cancelled() }}"
			case "actions/upload-artifact":
				wantIf = "failure() && steps.journeys.outcome == 'failure'"
			}
			if step.If != wantIf {
				t.Errorf("job %s, step %q: if is %q, want %q", name, step.Uses+step.Run, step.If, wantIf)
			}
			command := strings.TrimSpace(step.Run)
			if m := target.FindStringSubmatch(command); m != nil && m[1] != "" {
				got = append(got, strings.Fields(m[1])...)
			} else if m != nil {
				got = append(got, "fast")
			}
			// The one early green end is the empty diff of a pull request.
			if strings.HasSuffix(command, "\nmake journeys") && len(exit.FindAllString(command, -1)) == 1 {
				got = append(got, "journeys")
			}
		}
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("the workflow runs %v, want each of %v once", got, want)
	}
}

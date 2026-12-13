package eval

import (
	"context"
	"os/exec"
	"testing"
	"time"
)

// oracle solves each task with a hand-written answer and shell edit. If the
// oracle fails a task, the task's checks are wrong, not the agent.
var oracle = map[string]struct{ answer, sh string }{
	"module-name":    {"example.com/calc", ""},
	"two-facts":      {"Port 8080; Go 1.22", ""},
	"readme-command": {"`go run ./cmd/server`", ""},
	"find-todo":      {"mathx/mathx.go: TODO: guard against overflow", ""},
	"list-exported":  {"Add, Sub, Mul, Abs", ""},
	"no-such-file":   {"No. There is no database.go.", ""},
	"line-count":     {"25", ""},
	"change-port":    {"done", "sed -i 's/port: 8080/port: 9090/' config.yaml"},
	"bump-version":   {"done", "echo 1.3.0 > VERSION"},
	"doc-comment":    {"done", "sed -i 's#^func Sub#// Sub returns a minus b.\\nfunc Sub#' mathx/mathx.go"},
	"create-notes":   {"done", "echo 'A tiny HTTP calculator service.' > NOTES.md"},
	"add-max":        {"done", "printf '\\n// Max returns the larger of a and b.\\nfunc Max(a, b int) int {\\n\\tif a > b {\\n\\t\\treturn a\\n\\t}\\n\\treturn b\\n}\\n' >> mathx/mathx.go"},
	"fix-go-bug":     {"fixed", "sed -i '0,/return a - b/s//return a + b/' mathx/mathx.go"},
	"fix-py-bug":     {"fixed", "sed -i 's/(len(xs) - 1)/len(xs)/' stats.py"},
	"rename-func":    {"done", "sed -i 's/maximum/max_value/g' stats.py test_stats.py"},
}

type fnRunner func(dir string) Outcome

func (fnRunner) Name() string { return "fn" }
func (f fnRunner) Run(_ context.Context, dir, _ string) Outcome {
	return f(dir)
}

func loadSuite(t *testing.T) *Suite {
	t.Helper()
	s, err := Load("../../eval/tasks.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Tasks) != len(oracle) {
		t.Fatalf("suite has %d tasks, oracle covers %d", len(s.Tasks), len(oracle))
	}
	return s
}

func TestOraclePassesEveryTask(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test / python in fixtures")
	}
	s := loadSuite(t)
	for _, task := range s.Tasks {
		o := oracle[task.ID]
		r := fnRunner(func(dir string) Outcome {
			if o.sh != "" {
				cmd := exec.Command("bash", "-c", o.sh)
				cmd.Dir = dir
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%s: oracle edit failed: %v %s", task.ID, err, out)
				}
			}
			return Outcome{Answer: o.answer}
		})
		a, err := s.attempt(context.Background(), r, task, 1, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if !a.Pass {
			t.Errorf("%s: oracle failed checks: %+v", task.ID, a.Checks)
		}
	}
}

func TestDoNothingFailsEveryTask(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	s := loadSuite(t)
	r := fnRunner(func(string) Outcome { return Outcome{Answer: "I don't know."} })
	for _, task := range s.Tasks {
		a, err := s.attempt(context.Background(), r, task, 1, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if a.Pass {
			t.Errorf("%s passes without the agent doing anything", task.ID)
		}
	}
}

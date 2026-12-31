// Command shardtest runs the tests of Go packages as shards, several test
// processes at once, so a suite's time is its slowest shard, not its sum:
//
//	go run ./tools/shardtest --json <file> [--procs N] [--shard-seconds S] -- [go build flags] <packages>
//
// Each package's test binary is built once (go test -c with the build flags).
// Its top-level tests are read from the package's test files and split into
// shards of about S seconds, by the times of earlier runs, kept beside the
// --json file in <file>.times (1 s for a test it does not know). Each shard is one process of
// the binary with -test.run naming its tests exactly, so a shard has its own
// test hooks and, for the store and API suites, its own database run
// (storetest.Main). At most N shards run at once.
//
// --shard-seconds 0 never splits a package and --procs 1 runs one process at
// a time: together they are the plain one-package-at-a-time run the suites
// use on the shared Oracle database (ADR 0009's session budget).
//
// The run fails when a test fails, a binary does not build, a shard exits
// with an error, or the tests that ran are not exactly the tests the files
// declare: no test is ever dropped by the split. Every test2json event goes
// to the --json file; the terminal gets the failed tests with their output
// and one summary line. Exit statuses: 0 passed, 1 failed, 2 a refused
// command line.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// event is one line of test2json.
type event struct {
	Action  string
	Package string
	Test    string
	Elapsed float64
	Output  string
}

type pkg struct {
	ImportPath, Dir           string
	TestGoFiles, XTestGoFiles []string
	bin                       string
	tests                     []string
}

type shard struct {
	pkg   *pkg
	tests []string
	cost  float64
	all   bool // the package's only shard: no -test.run
}

func main() {
	jsonFile := flag.String("json", "", "the file every test event is written to, and the last run's times are read from")
	procs := flag.Int("procs", max(2, runtime.NumCPU()-2), "shards run at once")
	shardSeconds := flag.Float64("shard-seconds", 15, "the size of a shard; 0 never splits a package")
	timeout := flag.Duration("timeout", 60*time.Minute, "a shard's -test.timeout: a hang bound")
	flag.Parse()
	if *jsonFile == "" || *procs < 1 || *shardSeconds < 0 || flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: shardtest --json <file> [--procs N] [--shard-seconds S] -- [go build flags] <packages>")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	ok, err := run(ctx, *jsonFile, *procs, *shardSeconds, *timeout, flag.Args())
	if err != nil {
		fmt.Fprintln(os.Stderr, "shardtest:", err)
	}
	if err != nil || !ok {
		stop()
		os.Exit(1)
	}
}

func run(ctx context.Context, jsonFile string, procs int, shardSeconds float64, timeout time.Duration, args []string) (bool, error) {
	// The go build flags are every argument before the first package pattern.
	split := slices.IndexFunc(args, func(a string) bool { return !strings.HasPrefix(a, "-") })
	if split < 0 {
		return false, errors.New("no package named")
	}
	build, patterns := args[:split], args[split:]
	for _, f := range build {
		if !strings.Contains(f, "=") && f != "-race" {
			return false, fmt.Errorf("build flag %s: write a flag with a value as -flag=value", f)
		}
	}
	times := lastTimes(jsonFile + ".times")
	pkgs, err := list(ctx, build, patterns)
	if err != nil {
		return false, err
	}
	tmp, err := os.MkdirTemp("", "shardtest-")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	start := time.Now()
	if err := compile(ctx, build, pkgs, tmp); err != nil {
		return false, err
	}
	built := time.Since(start)

	var shards []*shard
	declared := map[string]bool{}
	for _, p := range pkgs {
		for _, t := range p.tests {
			declared[p.ImportPath+" "+t] = true
		}
		shards = append(shards, plan(p, times[p.ImportPath], shardSeconds)...)
	}
	// Longest first, so the long shards never queue behind short ones.
	sort.SliceStable(shards, func(i, j int) bool { return shards[i].cost > shards[j].cost })

	out, err := os.Create(jsonFile) //nolint:gosec // the caller's own output file
	if err != nil {
		return false, err
	}
	defer func() { _ = out.Close() }()
	r := &results{out: bufio.NewWriter(out), ran: map[string]string{}, output: map[string][]string{}, times: times}
	var wg sync.WaitGroup
	slots := make(chan struct{}, procs)
	for _, s := range shards {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			if ctx.Err() != nil {
				r.broke(s, "not run: interrupted")
				return
			}
			if err := s.run(ctx, timeout, r); err != nil {
				r.broke(s, err.Error())
			}
		}()
	}
	wg.Wait()
	if err := r.out.Flush(); err != nil {
		return false, err
	}
	// Best effort: without the file the next run splits by count.
	if raw, err := json.Marshal(times); err == nil {
		_ = os.WriteFile(jsonFile+".times", raw, 0o600)
	}

	// What ran is exactly what the files declare.
	var passed, failed, skipped int
	var problems []string
	for key, action := range r.ran {
		switch action {
		case "pass":
			passed++
		case "skip":
			skipped++
		default:
			failed++
			problems = append(problems, "FAIL "+key)
		}
		if !declared[key] {
			problems = append(problems, "ran but not declared: "+key)
		}
	}
	for key := range declared {
		if _, ok := r.ran[key]; !ok {
			problems = append(problems, "declared but did not finish: "+key)
		}
	}
	problems = append(problems, r.broken...)
	sort.Strings(problems)
	for _, p := range problems {
		fmt.Println(p)
		if key, ok := strings.CutPrefix(p, "FAIL "); ok {
			for _, line := range r.output[key] {
				fmt.Print("    ", line)
			}
		}
	}
	fmt.Printf("shardtest: %d tests in %d packages and %d shards: %d passed, %d failed, %d skipped; build %.0f s, total %.0f s (events: %s)\n",
		len(r.ran), len(pkgs), len(shards), passed, failed, skipped, built.Seconds(), time.Since(start).Seconds(), jsonFile)
	return len(problems) == 0, nil
}

// lastTimes reads the seconds each top-level test took on its last run.
func lastTimes(file string) map[string]map[string]float64 {
	times := map[string]map[string]float64{}
	if raw, err := os.ReadFile(file); err == nil { //nolint:gosec // beside the caller's own output file
		_ = json.Unmarshal(raw, &times)
	}
	return times
}

// list resolves the patterns to the packages that have test files, with the
// top-level tests those files declare under the build flags' tags.
func list(ctx context.Context, build, patterns []string) ([]*pkg, error) {
	args := append([]string{"list", "-json=ImportPath,Dir,TestGoFiles,XTestGoFiles"}, build...)
	cmd := exec.CommandContext(ctx, "go", append(args, patterns...)...) //nolint:gosec // the caller's build flags and packages, as arguments
	cmd.Stderr = os.Stderr
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	var pkgs []*pkg
	dec := json.NewDecoder(bytes.NewReader(raw))
	for dec.More() {
		p := &pkg{}
		if err := dec.Decode(p); err != nil {
			return nil, fmt.Errorf("go list: %w", err)
		}
		for _, name := range slices.Concat(p.TestGoFiles, p.XTestGoFiles) {
			f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(p.Dir, name), nil, parser.SkipObjectResolution)
			if err != nil {
				return nil, err
			}
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Recv != nil || fn.Name.Name == "TestMain" {
					continue
				}
				for _, prefix := range []string{"Test", "Example", "Fuzz"} {
					if rest, ok := strings.CutPrefix(fn.Name.Name, prefix); ok && (rest == "" || rest[0] < 'a' || rest[0] > 'z') {
						p.tests = append(p.tests, fn.Name.Name)
					}
				}
			}
		}
		if len(p.tests) > 0 {
			sort.Strings(p.tests)
			pkgs = append(pkgs, p)
		}
	}
	return pkgs, nil
}

// compile builds every package's test binary into dir, a few at a time: the
// go command shares its build cache between them.
func compile(ctx context.Context, build []string, pkgs []*pkg, dir string) error {
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	errs := make([]error, len(pkgs))
	for i, p := range pkgs {
		p.bin = filepath.Join(dir, fmt.Sprintf("%03d.test", i))
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			args := append([]string{"test", "-c", "-o", p.bin}, build...)
			build := exec.CommandContext(ctx, "go", append(args, p.ImportPath)...) //nolint:gosec // the caller's build flags and a package path from go list
			if out, err := build.CombinedOutput(); err != nil {
				errs[i] = fmt.Errorf("build %s: %w\n%s", p.ImportPath, err, out)
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// plan splits p's tests into shards of about seconds each: the longest test
// first, each into the lightest shard.
func plan(p *pkg, times map[string]float64, seconds float64) []*shard {
	cost := func(t string) float64 {
		if s, ok := times[t]; ok {
			return max(s, 0.01)
		}
		return 1
	}
	total := 0.0
	for _, t := range p.tests {
		total += cost(t)
	}
	n := 1
	if seconds > 0 {
		n = min(len(p.tests), max(1, int(total/seconds+0.999)))
	}
	if n == 1 {
		return []*shard{{pkg: p, tests: p.tests, cost: total, all: true}}
	}
	tests := slices.Clone(p.tests)
	sort.SliceStable(tests, func(i, j int) bool { return cost(tests[i]) > cost(tests[j]) })
	shards := make([]*shard, n)
	for i := range shards {
		shards[i] = &shard{pkg: p}
	}
	for _, t := range tests {
		s := slices.MinFunc(shards, func(a, b *shard) int {
			switch {
			case a.cost < b.cost:
				return -1
			case a.cost > b.cost:
				return 1
			}
			return 0
		})
		s.tests, s.cost = append(s.tests, t), s.cost+cost(t)
	}
	return shards
}

// results collects what every shard reports.
type results struct {
	mu     sync.Mutex
	out    *bufio.Writer
	ran    map[string]string   // "package test" of a top-level test: its final action
	output map[string][]string // the same key: the test's output, subtests included
	broken []string
	times  map[string]map[string]float64 // package, test: seconds, kept for the next run's split
}

func (r *results) broke(s *shard, why string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.broken = append(r.broken, fmt.Sprintf("BROKEN %s (shard of %d tests): %s", s.pkg.ImportPath, len(s.tests), why))
}

// run executes the shard's process in the package's directory, as go test
// does, and records its events.
func (s *shard) run(ctx context.Context, timeout time.Duration, r *results) error {
	args := []string{"-test.v=test2json", "-test.count=1", "-test.timeout=" + timeout.String()}
	if !s.all {
		args = append(args, "-test.run=^("+strings.Join(s.tests, "|")+")$")
	}
	test := exec.CommandContext(ctx, s.pkg.bin, args...) //nolint:gosec // the test binary this run built
	test.Dir = s.pkg.Dir
	test.Cancel = func() error { return test.Process.Signal(os.Interrupt) }
	test.WaitDelay = 30 * time.Second
	// Not under ctx: it ends when the test's output does.
	conv := exec.CommandContext(context.WithoutCancel(ctx), "go", "tool", "test2json", "-p", s.pkg.ImportPath, "-t") //nolint:gosec // a package path from go list
	pipe, err := test.StdoutPipe()
	if err != nil {
		return err
	}
	test.Stderr = test.Stdout
	conv.Stdin = pipe
	events, err := conv.StdoutPipe()
	if err != nil {
		return err
	}
	if err := conv.Start(); err != nil {
		return err
	}
	if err := test.Start(); err != nil {
		return err
	}
	var tail []string // the output outside any test: a panic, a TestMain failure
	sc := bufio.NewScanner(events)
	sc.Buffer(make([]byte, 1<<20), 1<<26)
	for sc.Scan() {
		var e event
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		r.mu.Lock()
		_, _ = r.out.Write(append(sc.Bytes(), '\n'))
		top, _, _ := strings.Cut(e.Test, "/")
		key := e.Package + " " + top
		switch {
		case e.Test == "":
			if e.Action == "output" {
				tail = append(tail, e.Output)
				tail = tail[max(0, len(tail)-40):]
			}
		case e.Action == "output":
			r.output[key] = append(r.output[key], e.Output)
		case top == e.Test && (e.Action == "pass" || e.Action == "fail" || e.Action == "skip"):
			r.ran[key] = e.Action
			if r.times[e.Package] == nil {
				r.times[e.Package] = map[string]float64{}
			}
			r.times[e.Package][e.Test] = e.Elapsed
			if e.Action != "fail" {
				delete(r.output, key)
			}
		}
		r.mu.Unlock()
	}
	testErr := test.Wait()
	_ = conv.Wait()
	if testErr != nil {
		r.mu.Lock()
		failed := slices.ContainsFunc(s.tests, func(t string) bool { return r.ran[s.pkg.ImportPath+" "+t] == "fail" })
		r.mu.Unlock()
		if !failed {
			return fmt.Errorf("%w\n    %s", testErr, strings.Join(tail, "    "))
		}
	}
	return nil
}

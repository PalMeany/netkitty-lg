package agent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/PalMeany/netkitty-lg/internal/proto"
	"github.com/PalMeany/netkitty-lg/internal/target"
)

// Lookup finds a binary in PATH; replaced in tests.
var Lookup = exec.LookPath

// BuildCommand turns a validated request into an argv. The target is always
// a resolved, public IP literal by now, and the argv is passed to exec
// directly — there is no shell anywhere in this path.
func BuildCommand(tool string, ip netip.Addr) (argv []string, note string, err error) {
	ipStr := ip.String()
	v6 := ip.Is6()
	switch tool {
	case proto.ToolPing:
		if runtime.GOOS == "darwin" { // development only
			bin := "ping"
			if v6 {
				bin = "ping6"
			}
			return []string{bin, "-c", "5", "-i", "0.5", ipStr}, "", nil
		}
		fam := "-4"
		if v6 {
			fam = "-6"
		}
		return []string{"ping", fam, "-n", "-c", "5", "-i", "0.5", "-W", "2", ipStr}, "", nil
	case proto.ToolMTR:
		if _, err := Lookup("mtr"); err == nil {
			fam := "-4"
			if v6 {
				fam = "-6"
			}
			return []string{"mtr", fam, "--report", "--report-wide", "--aslookup", "--show-ips", "-c", "5", "-n", ipStr},
				"mtr: 5 циклов, отчёт появится через ~10 с", nil
		}
		argv, _, err := BuildCommand(proto.ToolTraceroute, ip)
		return argv, "mtr не установлен на сервере — выполняю traceroute", err
	case proto.ToolTraceroute:
		if _, err := Lookup("traceroute"); err == nil {
			fam := "-4"
			if v6 {
				fam = "-6"
			}
			return []string{"traceroute", fam, "-n", "-q", "1", "-w", "1", "-m", "25", ipStr}, "", nil
		}
		if _, err := Lookup("tracepath"); err == nil {
			bin := "tracepath"
			if v6 {
				if _, err := Lookup("tracepath6"); err == nil {
					bin = "tracepath6"
				}
			}
			return []string{bin, "-n", "-m", "25", ipStr}, "traceroute не установлен — использую tracepath", nil
		}
		return nil, "", errors.New("на сервере нет ни traceroute, ни tracepath")
	}
	return nil, "", fmt.Errorf("инструмент %q не поддерживается агентом", tool)
}

// Runner executes Looking Glass commands with a concurrency cap and a
// per-command timeout.
type Runner struct {
	Timeout  time.Duration
	MaxTasks int
	Resolver target.Resolver // nil = system resolver
	// Build overrides BuildCommand (tests).
	Build func(tool string, ip netip.Addr) ([]string, string, error)

	mu      sync.Mutex
	running map[string]context.CancelFunc
}

// Emit receives output envelopes (out lines and a final done).
type Emit func(proto.Envelope)

// Start launches the task asynchronously.
func (r *Runner) Start(parent context.Context, req proto.Envelope, emit Emit) {
	r.mu.Lock()
	if r.running == nil {
		r.running = map[string]context.CancelFunc{}
	}
	max := r.MaxTasks
	if max <= 0 {
		max = 2
	}
	if len(r.running) >= max {
		r.mu.Unlock()
		emit(proto.Envelope{Type: proto.TypeDone, Task: req.Task, Exit: -1, Error: "агент занят, попробуйте через пару секунд"})
		return
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	r.running[req.Task] = cancel
	r.mu.Unlock()

	go func() {
		defer func() {
			cancel()
			r.mu.Lock()
			delete(r.running, req.Task)
			r.mu.Unlock()
		}()
		exit, err := r.run(ctx, req, emit)
		done := proto.Envelope{Type: proto.TypeDone, Task: req.Task, Exit: exit}
		if err != nil {
			done.Error = err.Error()
		}
		emit(done)
	}()
}

// Cancel aborts a running task (the browser went away).
func (r *Runner) Cancel(task string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.running[task]; ok {
		c()
	}
}

func (r *Runner) run(ctx context.Context, req proto.Envelope, emit Emit) (int, error) {
	line := func(s string) { emit(proto.Envelope{Type: proto.TypeOutput, Task: req.Task, Line: s}) }

	// Validate again on the agent: never trust the hub blindly.
	t, err := target.Parse(req.Target, false)
	if err != nil {
		return -1, err
	}
	ip, err := target.Resolve(ctx, r.Resolver, t, req.Family)
	if err != nil {
		return -1, err
	}
	build := r.Build
	if build == nil {
		build = BuildCommand
	}
	argv, note, err := build(req.Tool, ip)
	if err != nil {
		return -1, err
	}
	if note != "" {
		line("# " + note)
	}
	if t.Kind == target.KindDomain {
		line(fmt.Sprintf("# %s → %s", t.Raw, ip))
	}
	line("$ " + strings.Join(argv, " "))
	// tracepath/traceroute use stdio buffering when stdout is a pipe, so
	// without stdbuf the browser would see nothing until the very end.
	if sb, err := Lookup("stdbuf"); err == nil && runtime.GOOS == "linux" {
		argv = append([]string{sb, "-oL", "-eL"}, argv...)
	}

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	cmd.WaitDelay = 2 * time.Second
	setProcAttr(cmd)
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		return -1, fmt.Errorf("не удалось запустить %s: %v", argv[0], err)
	}
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 4096), 64*1024)
		n := 0
		for sc.Scan() {
			if n++; n > 500 { // output cap; drain the rest silently
				continue
			}
			line(sc.Text())
		}
		io.Copy(io.Discard, pr)
	}()
	werr := cmd.Wait()
	pw.Close()
	<-scanDone
	if ctx.Err() == context.DeadlineExceeded {
		return -1, errors.New("превышен лимит времени на команду")
	}
	if ctx.Err() != nil {
		return -1, errors.New("отменено")
	}
	if werr != nil {
		var ee *exec.ExitError
		if errors.As(werr, &ee) {
			return ee.ExitCode(), nil
		}
		return -1, werr
	}
	return 0, nil
}

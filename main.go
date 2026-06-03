package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BurntSushi/toml"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// ── Status ───────────────────────────────────────────────────────────────────

type Status int

const (
	StatusPending Status = iota
	StatusStarting
	StatusRunning
	StatusStopping
	StatusDone
	StatusFailed
	StatusSkipped
)

var statusLabels = [...]string{"pending", "starting", "running", "stopping", "done", "failed", "skipped"}
var statusIcons = [...]string{"○", "⟳", "●", "⟳", "✓", "✗", "−"}

func (s Status) Label() string { return statusLabels[s] }
func (s Status) Icon() string  { return statusIcons[s] }

// ── Types ────────────────────────────────────────────────────────────────────

type Container struct {
	VMID       int
	Name       string
	OSType     string
	WasRunning bool
	Status     Status
	LastLine   string
	Output     []string
}

type Config struct {
	Exclude     []int `toml:"exclude"`
	NoStart     bool  `toml:"no_start"`
	Concurrency int   `toml:"concurrency"`
}

// ── Update commands (cache-free) ─────────────────────────────────────────────

var updateCmds = map[string]string{
	"alpine":    "apk update && apk upgrade && rm -rf /var/cache/apk/*",
	"debian":    "apt-get update && apt-get upgrade -y && apt-get clean && rm -rf /var/lib/apt/lists/*",
	"ubuntu":    "apt-get update && apt-get upgrade -y && apt-get clean && rm -rf /var/lib/apt/lists/*",
	"fedora":    "dnf upgrade -y && dnf clean all",
	"centos":    "dnf upgrade -y && dnf clean all",
	"rocky":     "dnf upgrade -y && dnf clean all",
	"archlinux": "pacman -Syu --noconfirm && pacman -Sc --noconfirm",
}

// ── Styles ───────────────────────────────────────────────────────────────────

var (
	styleTitle  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("14"))
	styleHeader = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("6"))
	styleDim    = lipgloss.NewStyle().Faint(true)
	styleGreen  = lipgloss.NewStyle().Foreground(lipgloss.Color("10"))
	styleRed    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("9"))
	styleYellow = lipgloss.NewStyle().Foreground(lipgloss.Color("11"))
	styleCyan   = lipgloss.NewStyle().Foreground(lipgloss.Color("14"))
	styleBorder = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("8")).
			Padding(0, 1)
	styleFailPanel = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("9")).
			Padding(0, 1)
)

func statusStyle(s Status) lipgloss.Style {
	switch s {
	case StatusStarting, StatusStopping:
		return styleYellow
	case StatusRunning:
		return styleCyan
	case StatusDone:
		return styleGreen
	case StatusFailed:
		return styleRed
	default:
		return styleDim
	}
}

// ── String helpers ────────────────────────────────────────────────────────────

func padRight(s string, n int) string {
	r := []rune(s)
	if len(r) >= n {
		return string(r[:n])
	}
	return s + strings.Repeat(" ", n-len(r))
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n <= 1 {
		return "…"
	}
	return string(r[:n-1]) + "…"
}

// ── Table renderer (shared by static preview and live TUI) ───────────────────

const (
	colVMID   = 6
	colName   = 18
	colOS     = 10
	colStatus = 14
)

func renderTable(containers []*Container, width int, title string) string {
	inner := width - 4 // account for border + padding
	if inner < 40 {
		inner = 40
	}
	wOut := inner - colVMID - colName - colOS - colStatus - 8
	if wOut < 8 {
		wOut = 8
	}

	header := styleHeader.Render(
		padRight("VMID", colVMID) + "  " +
			padRight("Name", colName) + "  " +
			padRight("OS", colOS) + "  " +
			padRight("Status", colStatus) + "  " +
			"Output",
	)
	sep := styleDim.Render(strings.Repeat("─", inner))

	lines := []string{header, sep}
	for _, ct := range containers {
		raw := ct.Status.Icon() + " " + ct.Status.Label()
		statusCell := statusStyle(ct.Status).Render(padRight(raw, colStatus))
		outCell := styleDim.Render(truncate(ct.LastLine, wOut))

		row := padRight(strconv.Itoa(ct.VMID), colVMID) + "  " +
			padRight(ct.Name, colName) + "  " +
			padRight(ct.OSType, colOS) + "  " +
			statusCell + "  " +
			outCell
		lines = append(lines, row)
	}

	content := strings.Join(lines, "\n")
	box := styleBorder.Width(inner).Render(content)

	if title != "" {
		return styleTitle.Render(title) + "\n" + box
	}
	return box
}

// ── Events ────────────────────────────────────────────────────────────────────

type eventKind int

const (
	evUpdate  eventKind = iota // status or last-line changed
	evOutput                   // append a line to output log
	evFailure                  // container failed, needs user input
	evAllDone                  // all goroutines finished
)

type event struct {
	Kind   eventKind
	VMID   int
	Status Status
	Line   string
}

type eventMsg event

func waitForEvent(ch <-chan event) tea.Cmd {
	return func() tea.Msg { return eventMsg(<-ch) }
}

// ── Bubbletea model ───────────────────────────────────────────────────────────

type model struct {
	containers  []*Container
	byVMID      map[int]*Container
	eventCh     <-chan event
	responseCh  chan<- string
	failureVMID int // VMID of container awaiting user input, 0 = none
	done        bool
	width       int
}

func newModel(containers []*Container, eventCh <-chan event, responseCh chan<- string) model {
	m := model{
		containers: containers,
		byVMID:     make(map[int]*Container, len(containers)),
		eventCh:    eventCh,
		responseCh: responseCh,
		width:      100,
	}
	for _, c := range containers {
		m.byVMID[c.VMID] = c
	}
	return m
}

func (m model) Init() tea.Cmd {
	return waitForEvent(m.eventCh)
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {

	case tea.WindowSizeMsg:
		m.width = msg.Width
		return m, nil

	case tea.KeyMsg:
		if m.failureVMID != 0 {
			switch strings.ToLower(msg.String()) {
			case "s":
				m.responseCh <- "skip"
				m.failureVMID = 0
			case "r":
				m.responseCh <- "retry"
				m.failureVMID = 0
			case "a":
				m.responseCh <- "abort"
				m.failureVMID = 0
			}
		}
		if msg.String() == "ctrl+c" {
			return m, tea.Quit
		}
		return m, nil

	case eventMsg:
		ev := event(msg)
		ct := m.byVMID[ev.VMID]

		switch ev.Kind {
		case evUpdate:
			if ct != nil {
				ct.Status = ev.Status
				if ev.Line != "" {
					ct.LastLine = ev.Line
				}
			}
		case evOutput:
			if ct != nil {
				ct.Output = append(ct.Output, ev.Line)
				ct.LastLine = ev.Line
			}
		case evFailure:
			if ct != nil {
				m.failureVMID = ev.VMID
			}
		case evAllDone:
			m.done = true
			return m, tea.Quit
		}

		if m.done {
			return m, nil
		}
		return m, waitForEvent(m.eventCh)
	}

	return m, nil
}

func (m model) View() string {
	done, failed, running := 0, 0, 0
	for _, ct := range m.containers {
		switch ct.Status {
		case StatusDone:
			done++
		case StatusFailed:
			failed++
		case StatusRunning, StatusStarting, StatusStopping:
			running++
		}
	}

	title := fmt.Sprintf("pctx  ●  %d containers   %s %d   %s %d   %s %d",
		len(m.containers),
		styleGreen.Render("✓"), done,
		styleRed.Render("✗"), failed,
		styleCyan.Render("●"), running,
	)

	var sb strings.Builder
	sb.WriteString(renderTable(m.containers, m.width, title))
	sb.WriteString("\n")

	if m.failureVMID != 0 {
		ct := m.byVMID[m.failureVMID]
		sb.WriteString("\n")

		rule := styleRed.Render(fmt.Sprintf("  ✗  %d (%s) — failed", ct.VMID, ct.Name))
		sb.WriteString(rule + "\n\n")

		if len(ct.Output) > 0 {
			lines := ct.Output
			if len(lines) > 20 {
				lines = lines[len(lines)-20:]
			}
			panel := styleFailPanel.Width(m.width - 4).Render(strings.Join(lines, "\n"))
			sb.WriteString(panel + "\n\n")
		}

		sb.WriteString(fmt.Sprintf("  %s skip   %s retry   %s abort all\n",
			styleGreen.Render("[s]"),
			styleYellow.Render("[r]"),
			styleRed.Render("[a]"),
		))
	}

	return sb.String()
}

// ── PCT helpers ───────────────────────────────────────────────────────────────

func pctList() ([]map[string]string, error) {
	out, err := exec.Command("pct", "list").Output()
	if err != nil {
		return nil, fmt.Errorf("pct list: %w", err)
	}
	var rows []map[string]string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n")[1:] {
		fields := strings.Fields(line)
		if len(fields) >= 3 {
			rows = append(rows, map[string]string{
				"vmid": fields[0], "status": fields[1], "name": fields[2],
			})
		}
	}
	return rows, nil
}

func pctOSType(vmid int) string {
	out, err := exec.Command("pct", "config", strconv.Itoa(vmid)).Output()
	if err != nil {
		return "unknown"
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "ostype:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "ostype:"))
		}
	}
	return "unknown"
}

func pctWaitRunning(vmid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		out, err := exec.Command("pct", "status", strconv.Itoa(vmid)).Output()
		if err == nil && strings.Contains(string(out), "running") {
			return true
		}
		time.Sleep(time.Second)
	}
	return false
}

// ── Runner goroutines ─────────────────────────────────────────────────────────

// executeOnce performs one full attempt: (optionally start) → exec → (optionally stop).
// Returns true on success, false on failure. The container's Output is NOT touched here;
// all output is sent via evOutput events so the model can store it safely.
func executeOnce(
	vmid int,
	wasRunning bool,
	command string,
	noStart bool,
	eventCh chan<- event,
	ctx context.Context,
) (success bool, startedByUs bool) {
	send := func(status Status, line string) {
		eventCh <- event{Kind: evUpdate, VMID: vmid, Status: status, Line: line}
	}
	sendOut := func(line string) {
		eventCh <- event{Kind: evOutput, VMID: vmid, Line: line}
	}

	// Start container if it was stopped
	if !wasRunning {
		if noStart {
			send(StatusSkipped, "stopped (--no-start)")
			return true, false // skipped is not a failure
		}
		send(StatusStarting, "starting container…")
		if err := exec.CommandContext(ctx, "pct", "start", strconv.Itoa(vmid)).Run(); err != nil {
			send(StatusFailed, "pct start failed: "+err.Error())
			sendOut("pct start: " + err.Error())
			return false, false
		}
		startedByUs = true
		if !pctWaitRunning(vmid, 60*time.Second) {
			send(StatusFailed, "timeout: container did not start")
			sendOut("timeout waiting for container to become running")
			// stop it since we started it
			exec.Command("pct", "stop", strconv.Itoa(vmid)).Run() //nolint
			return false, false
		}
		time.Sleep(2 * time.Second) // let init finish
	}

	send(StatusRunning, "")

	// Stream output via a pipe so we capture stdout + stderr together
	pr, pw, err := os.Pipe()
	if err != nil {
		send(StatusFailed, "internal pipe error")
		if startedByUs {
			cleanupStop(vmid, eventCh)
		}
		return false, startedByUs
	}

	cmd := exec.CommandContext(ctx, "pct", "exec", strconv.Itoa(vmid), "--", "/bin/sh", "-c", command)
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		pw.Close()
		pr.Close()
		send(StatusFailed, "exec failed: "+err.Error())
		sendOut("exec: " + err.Error())
		if startedByUs {
			cleanupStop(vmid, eventCh)
		}
		return false, startedByUs
	}
	pw.Close()

	scanner := bufio.NewScanner(pr)
	for scanner.Scan() {
		sendOut(scanner.Text())
	}
	pr.Close()

	execErr := cmd.Wait()

	if startedByUs {
		cleanupStop(vmid, eventCh)
	}

	if execErr != nil {
		// Distinguish context cancellation (abort) from real failure
		if ctx.Err() != nil {
			send(StatusSkipped, "aborted")
			return true, startedByUs // treat as non-failure so we don't prompt
		}
		send(StatusFailed, fmt.Sprintf("exit error: %v", execErr))
		return false, startedByUs
	}

	send(StatusDone, "completed")
	return true, startedByUs
}

func cleanupStop(vmid int, eventCh chan<- event) {
	eventCh <- event{Kind: evUpdate, VMID: vmid, Status: StatusStopping, Line: "stopping container…"}
	exec.Command("pct", "stop", strconv.Itoa(vmid)).Run() //nolint
}

func runContainer(
	vmid int,
	name, ostype string,
	wasRunning bool,
	command string,
	noStart bool,
	eventCh chan<- event,
	responseCh <-chan string,
	failureMu *sync.Mutex,
	abortFlag *int32,
	wg *sync.WaitGroup,
	ctx context.Context,
	sem chan struct{},
) {
	defer wg.Done()

	// Acquire semaphore slot before doing any real work
	sem <- struct{}{}
	defer func() { <-sem }()

	if command == "" {
		eventCh <- event{Kind: evUpdate, VMID: vmid, Status: StatusSkipped, Line: "no --update command for ostype '" + ostype + "'"}
		return
	}

	for {
		if atomic.LoadInt32(abortFlag) != 0 {
			eventCh <- event{Kind: evUpdate, VMID: vmid, Status: StatusSkipped, Line: "aborted"}
			return
		}

		ok, _ := executeOnce(vmid, wasRunning, command, noStart, eventCh, ctx)
		if ok {
			return
		}

		// Failure: acquire mutex so only one failure prompt appears at a time
		failureMu.Lock()

		if atomic.LoadInt32(abortFlag) != 0 {
			failureMu.Unlock()
			eventCh <- event{Kind: evUpdate, VMID: vmid, Status: StatusSkipped, Line: "aborted"}
			return
		}

		eventCh <- event{Kind: evFailure, VMID: vmid}
		response := <-responseCh
		failureMu.Unlock()

		switch response {
		case "retry":
			// Reset output before retry — send a marker line
			eventCh <- event{Kind: evOutput, VMID: vmid, Line: "--- retrying ---"}
			continue
		case "abort":
			atomic.StoreInt32(abortFlag, 1)
			eventCh <- event{Kind: evUpdate, VMID: vmid, Status: StatusSkipped, Line: "aborted"}
			return
		default: // skip
			return
		}
	}
}

// ── Config & flags ────────────────────────────────────────────────────────────

const defaultConfigPath = "/etc/pctx.conf"

type intList []int

func (l *intList) String() string {
	s := make([]string, len(*l))
	for i, v := range *l {
		s[i] = strconv.Itoa(v)
	}
	return strings.Join(s, ",")
}

func (l *intList) Set(val string) error {
	for _, part := range strings.Split(val, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return fmt.Errorf("invalid VMID %q", part)
		}
		*l = append(*l, n)
	}
	return nil
}

func loadConfig(path string) Config {
	var cfg Config
	if _, err := os.Stat(path); err == nil {
		if _, err := toml.DecodeFile(path, &cfg); err != nil {
			fmt.Fprintf(os.Stderr, "warning: could not parse %s: %v\n", path, err)
		}
	}
	return cfg
}

// ── Main ─────────────────────────────────────────────────────────────────────

func main() {
	var (
		configPath = flag.String("config", defaultConfigPath, "path to config file")
		doUpdate   = flag.Bool("update", false, "run OS-appropriate update commands (no cache left behind)")
		group       = flag.String("group", "", "only target containers of this OS type (e.g. alpine, debian)")
		noStart     = flag.Bool("no-start", false, "skip stopped containers instead of starting them")
		concurrency = flag.Int("concurrency", 0, "max containers to run at once (0 = unlimited)")
		exclude     intList
	)
	flag.Var(&exclude, "exclude", "comma-separated VMIDs to skip (repeatable)")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: pctx [flags] [command]\n\n")
		fmt.Fprintf(os.Stderr, "Run a command on all LXC containers in parallel.\n\n")
		fmt.Fprintf(os.Stderr, "Examples:\n")
		fmt.Fprintf(os.Stderr, "  pctx --update                         smart update all containers\n")
		fmt.Fprintf(os.Stderr, "  pctx --group alpine --update          update only alpine containers\n")
		fmt.Fprintf(os.Stderr, "  pctx --exclude 101,105 --update       skip containers 101 and 105\n")
		fmt.Fprintf(os.Stderr, "  pctx \"systemctl restart myservice\"     custom command on all containers\n\n")
		fmt.Fprintf(os.Stderr, "Flags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	cfg := loadConfig(*configPath)

	// CLI flags override config
	if !*noStart {
		*noStart = cfg.NoStart
	}
	if len(exclude) == 0 {
		exclude = cfg.Exclude
	}
	if *concurrency == 0 {
		*concurrency = cfg.Concurrency
	}

	command := strings.Join(flag.Args(), " ")
	if *doUpdate && command != "" {
		fmt.Fprintln(os.Stderr, "error: use either --update or a command, not both")
		os.Exit(1)
	}
	if !*doUpdate && command == "" {
		flag.Usage()
		os.Exit(1)
	}

	// Discover containers
	fmt.Println(styleDim.Render("Discovering containers…"))
	rows, err := pctList()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	if len(rows) == 0 {
		fmt.Println("No LXC containers found.")
		os.Exit(0)
	}

	// Fetch OS types in parallel
	ostypes := make([]string, len(rows))
	var wgDiscover sync.WaitGroup
	for i, row := range rows {
		wgDiscover.Add(1)
		go func(i int, vmid int) {
			defer wgDiscover.Done()
			ostypes[i] = pctOSType(vmid)
		}(i, mustAtoi(row["vmid"]))
	}
	wgDiscover.Wait()

	// Build container list
	excludeSet := make(map[int]bool, len(exclude))
	for _, id := range exclude {
		excludeSet[id] = true
	}

	var containers []*Container
	for i, row := range rows {
		vmid := mustAtoi(row["vmid"])
		if excludeSet[vmid] {
			continue
		}
		ot := ostypes[i]
		if *group != "" && ot != *group {
			continue
		}
		containers = append(containers, &Container{
			VMID:       vmid,
			Name:       row["name"],
			OSType:     ot,
			WasRunning: row["status"] == "running",
		})
	}

	if len(containers) == 0 {
		fmt.Println("No containers matched the filters.")
		os.Exit(0)
	}

	// Resolve command per container
	getCmd := func(ostype string) string {
		if *doUpdate {
			return updateCmds[ostype] // empty string if unknown → goroutine will skip
		}
		return command
	}

	// Show plan and confirm
	running := 0
	for _, c := range containers {
		if c.WasRunning {
			running++
		}
	}
	title := fmt.Sprintf("pctx — %d container(s)   %d running, %d stopped",
		len(containers), running, len(containers)-running)
	fmt.Println()
	fmt.Println(renderTable(containers, 100, title))
	fmt.Println()
	fmt.Printf("Run on %d container(s)? [Y/n]  ", len(containers))

	var reply string
	fmt.Scanln(&reply)
	reply = strings.ToLower(strings.TrimSpace(reply))
	if reply != "" && reply != "y" {
		fmt.Println(styleDim.Render("Cancelled."))
		os.Exit(0)
	}
	fmt.Println()

	// Set up channels and context
	eventCh := make(chan event, 256)
	responseCh := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var abortFlag int32
	var failureMu sync.Mutex
	var wg sync.WaitGroup

	// Semaphore limits concurrent execution; 0 means unlimited
	limit := *concurrency
	if limit <= 0 || limit > len(containers) {
		limit = len(containers)
	}
	sem := make(chan struct{}, limit)

	// Launch goroutines
	for _, ct := range containers {
		wg.Add(1)
		go runContainer(
			ct.VMID, ct.Name, ct.OSType, ct.WasRunning,
			getCmd(ct.OSType),
			*noStart,
			eventCh,
			responseCh,
			&failureMu,
			&abortFlag,
			&wg,
			ctx,
			sem,
		)
	}

	// When all goroutines finish, signal the TUI to quit
	go func() {
		wg.Wait()
		eventCh <- event{Kind: evAllDone}
	}()

	// Cancel context when abort is chosen (kills running pct exec processes)
	go func() {
		for {
			if atomic.LoadInt32(&abortFlag) != 0 {
				cancel()
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
	}()

	// Run TUI
	m := newModel(containers, eventCh, responseCh)
	p := tea.NewProgram(m, tea.WithOutput(os.Stderr))
	finalModel, err := p.Run()
	if err != nil {
		fmt.Fprintf(os.Stderr, "TUI error: %v\n", err)
	}

	// Print summary
	fm := finalModel.(model)
	done, failed, skipped := 0, 0, 0
	var failedCts []*Container
	for _, ct := range fm.containers {
		switch ct.Status {
		case StatusDone:
			done++
		case StatusFailed:
			failed++
			failedCts = append(failedCts, ct)
		case StatusSkipped:
			skipped++
		}
	}

	fmt.Println()
	fmt.Println(styleTitle.Render("── Summary ──────────────────────────────────────"))
	fmt.Printf("  %s  Done:    %d\n", styleGreen.Render("✓"), done)
	fmt.Printf("  %s  Failed:  %d\n", styleRed.Render("✗"), failed)
	fmt.Printf("  %s  Skipped: %d\n", styleDim.Render("−"), skipped)

	for _, ct := range failedCts {
		fmt.Println()
		header := styleRed.Render(fmt.Sprintf("── %d (%s) — full output ──", ct.VMID, ct.Name))
		fmt.Println(header)
		if len(ct.Output) > 0 {
			fmt.Println(styleFailPanel.Render(strings.Join(ct.Output, "\n")))
		} else {
			fmt.Println(styleDim.Render("  (no output captured)"))
		}
	}
}

func mustAtoi(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		panic(err)
	}
	return n
}

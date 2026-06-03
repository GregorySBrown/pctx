package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"golang.org/x/term"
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
	Node       string // Proxmox node that hosts this container
	WasRunning bool
	Status     Status
	LastLine   string
	Output     []string
}

// isLocal returns true when the container is on this node and can be reached
// with plain pct commands (no SSH hop needed).
func (c *Container) isLocal() bool {
	return c.Node == "" || c.Node == localNode
}

// pctExec returns an exec.Cmd for "pct exec <vmid> -- <args>" on the correct
// node, using SSH for containers on other cluster members.
func (c *Container) pctExec(ctx context.Context, args ...string) *exec.Cmd {
	pctArgs := append([]string{"exec", strconv.Itoa(c.VMID), "--"}, args...)
	if c.isLocal() {
		return exec.CommandContext(ctx, "pct", pctArgs...)
	}
	return exec.CommandContext(ctx, "ssh", append([]string{c.Node, "pct"}, pctArgs...)...)
}

type Config struct {
	Exclude     []int `toml:"exclude"`
	NoStart     bool  `toml:"no_start"`
	Concurrency int   `toml:"concurrency"`
}

// localNode is set once in main() to this node's short hostname.
var localNode string

// ── Update commands (cache-free) ─────────────────────────────────────────────

var updateCmds = map[string]string{
	"alpine":    "apk update && apk upgrade && rm -rf /var/cache/apk/*",
	"debian":    "DEBIAN_FRONTEND=noninteractive apt-get update && DEBIAN_FRONTEND=noninteractive apt-get upgrade -y && apt-get clean && rm -rf /var/lib/apt/lists/*",
	"ubuntu":    "DEBIAN_FRONTEND=noninteractive apt-get update && DEBIAN_FRONTEND=noninteractive apt-get upgrade -y && apt-get clean && rm -rf /var/lib/apt/lists/*",
	"fedora":    "dnf upgrade -y --assumeyes --setopt=strict=0 && dnf clean all",
	"centos":    "dnf upgrade -y --assumeyes --setopt=strict=0 && dnf clean all",
	"rocky":     "dnf upgrade -y --assumeyes --setopt=strict=0 && dnf clean all",
	"archlinux": "pacman -Syu --noconfirm && pacman -Sc --noconfirm",
}

// ── Styles ───────────────────────────────────────────────────────────────────

var (
	styleTitle  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("14"))
	styleHeader = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("6"))
	styleBold   = lipgloss.NewStyle().Bold(true)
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

// ── Table renderer ────────────────────────────────────────────────────────────

const (
	colVMID   = 6
	colName   = 18
	colOS     = 10
	colNode   = 12
	colStatus = 14
)

// renderTable draws the container list. The Node column is only shown when
// multiNode is true (i.e. containers span more than one Proxmox node).
func renderTable(containers []*Container, width int, title string, multiNode bool) string {
	inner := width - 4
	if inner < 40 {
		inner = 40
	}
	nodeW := 0
	if multiNode {
		nodeW = colNode + 2
	}
	wOut := inner - colVMID - colName - colOS - colStatus - 8 - nodeW
	if wOut < 8 {
		wOut = 8
	}

	hdr := padRight("VMID", colVMID) + "  " +
		padRight("Name", colName) + "  " +
		padRight("OS", colOS) + "  "
	if multiNode {
		hdr += padRight("Node", colNode) + "  "
	}
	hdr += padRight("Status", colStatus) + "  " + "Output"
	header := styleHeader.Render(hdr)
	sep := styleDim.Render(strings.Repeat("─", inner))

	lines := []string{header, sep}
	for _, ct := range containers {
		raw := ct.Status.Icon() + " " + ct.Status.Label()
		statusCell := statusStyle(ct.Status).Render(padRight(raw, colStatus))
		outCell := styleDim.Render(truncate(ct.LastLine, wOut))

		row := padRight(strconv.Itoa(ct.VMID), colVMID) + "  " +
			padRight(ct.Name, colName) + "  " +
			padRight(ct.OSType, colOS) + "  "
		if multiNode {
			row += padRight(ct.Node, colNode) + "  "
		}
		row += statusCell + "  " + outCell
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
	evUpdate  eventKind = iota
	evOutput
	evFailure
	evAllDone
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

// ── Broadcast model ───────────────────────────────────────────────────────────

type model struct {
	containers  []*Container
	byVMID      map[int]*Container
	eventCh     <-chan event
	responseCh  chan<- string
	failureVMID int
	done        bool
	width       int
	multiNode   bool
}

func newModel(containers []*Container, eventCh <-chan event, responseCh chan<- string, multiNode bool) model {
	m := model{
		containers: containers,
		byVMID:     make(map[int]*Container, len(containers)),
		eventCh:    eventCh,
		responseCh: responseCh,
		width:      100,
		multiNode:  multiNode,
	}
	for _, c := range containers {
		m.byVMID[c.VMID] = c
	}
	return m
}

func (m model) Init() tea.Cmd { return waitForEvent(m.eventCh) }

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
	sb.WriteString(renderTable(m.containers, m.width, title, m.multiNode))
	sb.WriteString("\n")

	if m.failureVMID != 0 {
		ct := m.byVMID[m.failureVMID]
		sb.WriteString("\n")
		sb.WriteString(styleRed.Render(fmt.Sprintf("  ✗  %d (%s) — failed", ct.VMID, ct.Name)) + "\n\n")
		if len(ct.Output) > 0 {
			lines := ct.Output
			if len(lines) > 20 {
				lines = lines[len(lines)-20:]
			}
			sb.WriteString(styleFailPanel.Width(m.width - 4).Render(strings.Join(lines, "\n")) + "\n\n")
		}
		sb.WriteString(fmt.Sprintf("  %s skip   %s retry   %s abort all\n",
			styleGreen.Render("[s]"),
			styleYellow.Render("[r]"),
			styleRed.Render("[a]"),
		))
	}

	return sb.String()
}

// ── Live watcher ──────────────────────────────────────────────────────────────

var (
	styleCursor = lipgloss.NewStyle().Foreground(lipgloss.Color("10")).Bold(true)
	logCmds     = map[string]string{
		"alpine":    "tail -n 0 -f /var/log/messages 2>/dev/null",
		"debian":    "journalctl -n 0 -f --no-pager 2>/dev/null || tail -n 0 -f /var/log/syslog",
		"ubuntu":    "journalctl -n 0 -f --no-pager 2>/dev/null || tail -n 0 -f /var/log/syslog",
		"fedora":    "journalctl -n 0 -f --no-pager",
		"centos":    "journalctl -n 0 -f --no-pager",
		"rocky":     "journalctl -n 0 -f --no-pager",
		"archlinux": "journalctl -n 0 -f --no-pager",
	}
)

func getLogCmd(ostype string) string {
	if cmd, ok := logCmds[ostype]; ok {
		return cmd
	}
	return "journalctl -n 0 -f --no-pager 2>/dev/null || tail -n 0 -f /var/log/syslog 2>/dev/null || tail -n 0 -f /var/log/messages 2>/dev/null"
}

type toggleDoneMsg struct {
	VMID    int
	Running bool
	Err     error
}

// doToggle starts or stops a container asynchronously and reports back via
// toggleDoneMsg. All container fields are captured before the goroutine runs
// to avoid data races with the model's Update path.
func doToggle(ct *Container) tea.Cmd {
	vmid := ct.VMID
	node := ct.Node
	isLocal := ct.isLocal()
	wasRunning := ct.WasRunning

	run := func(args ...string) error {
		if isLocal {
			return exec.Command(args[0], args[1:]...).Run()
		}
		return exec.Command("ssh", append([]string{node}, args...)...).Run()
	}
	statusOut := func() ([]byte, error) {
		if isLocal {
			return exec.Command("pct", "status", strconv.Itoa(vmid)).Output()
		}
		return exec.Command("ssh", node, "pct", "status", strconv.Itoa(vmid)).Output()
	}

	return func() tea.Msg {
		if wasRunning {
			err := run("pct", "stop", strconv.Itoa(vmid))
			return toggleDoneMsg{VMID: vmid, Running: err != nil, Err: err}
		}
		if err := run("pct", "start", strconv.Itoa(vmid)); err != nil {
			return toggleDoneMsg{VMID: vmid, Running: false, Err: err}
		}
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			if out, err := statusOut(); err == nil && strings.Contains(string(out), "running") {
				return toggleDoneMsg{VMID: vmid, Running: true}
			}
			time.Sleep(time.Second)
		}
		return toggleDoneMsg{VMID: vmid, Running: false, Err: fmt.Errorf("timeout waiting for container to start")}
	}
}

// Watcher actions reported back to the main loop.
const (
	actionQuit    = "quit"
	actionShell   = "shell"
	actionRefresh = "refresh"
	actionRun     = "run"
)

type watchResult struct {
	Action string
	VMID   int   // for actionShell
	Marked []int // for actionRun
}

type viewMode int

const (
	modeList viewMode = iota
	modeLog
)

type watchModel struct {
	containers []*Container
	byVMID     map[int]*Container
	eventCh    <-chan event
	cursor     int
	width      int
	height     int
	multiNode  bool

	mode      viewMode
	marked    map[int]bool
	toggling  map[int]string // VMID -> "starting" or "stopping"
	logVMID   int            // container being viewed in log mode
	logOffset int            // lines scrolled back from tail (0 = follow)
	flash     string         // transient status line (e.g. "marked 3")

	result watchResult
}

func newWatchModel(containers []*Container, eventCh <-chan event, multiNode bool) watchModel {
	byVMID := make(map[int]*Container, len(containers))
	for _, c := range containers {
		byVMID[c.VMID] = c
	}
	return watchModel{
		containers: containers,
		byVMID:     byVMID,
		eventCh:    eventCh,
		width:      100,
		height:     30,
		multiNode:  multiNode,
		marked:     make(map[int]bool),
		toggling:   make(map[int]string),
		result:     watchResult{Action: actionQuit},
	}
}

func (m watchModel) Init() tea.Cmd { return waitForEvent(m.eventCh) }

func (m watchModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
	case tea.KeyMsg:
		if m.mode == modeLog {
			return m.updateLog(msg)
		}
		return m.updateList(msg)
	case toggleDoneMsg:
		delete(m.toggling, msg.VMID)
		if ct := m.byVMID[msg.VMID]; ct != nil && msg.Err == nil {
			ct.WasRunning = msg.Running
			if !msg.Running {
				ct.LastLine = ""
			}
		}
		return m, nil
	case eventMsg:
		ev := event(msg)
		if ct := m.byVMID[ev.VMID]; ct != nil {
			switch ev.Kind {
			case evOutput:
				ct.LastLine = ev.Line
				ct.Output = append(ct.Output, ev.Line)
				// Cap per-container ring buffer so memory doesn't grow unbounded
				if len(ct.Output) > 2000 {
					ct.Output = ct.Output[len(ct.Output)-2000:]
				}
			case evUpdate:
				ct.Status = ev.Status
				if ev.Line != "" {
					ct.LastLine = ev.Line
				}
			}
		}
		return m, waitForEvent(m.eventCh)
	}
	return m, nil
}

func (m watchModel) updateList(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	m.flash = ""
	switch msg.String() {
	case "up", "k":
		if m.cursor > 0 {
			m.cursor--
		}
	case "down", "j":
		if m.cursor < len(m.containers)-1 {
			m.cursor++
		}
	case "home", "g":
		m.cursor = 0
	case "end", "G":
		if len(m.containers) > 0 {
			m.cursor = len(m.containers) - 1
		}
	case "s", "enter":
		if len(m.containers) > 0 {
			m.result = watchResult{Action: actionShell, VMID: m.containers[m.cursor].VMID}
			return m, tea.Quit
		}
	case " ":
		if len(m.containers) > 0 {
			ct := m.containers[m.cursor]
			if m.marked[ct.VMID] {
				delete(m.marked, ct.VMID)
			} else {
				m.marked[ct.VMID] = true
			}
			if m.cursor < len(m.containers)-1 {
				m.cursor++
			}
		}
	case "a":
		if len(m.marked) == len(m.containers) {
			m.marked = make(map[int]bool)
			m.flash = "cleared all marks"
		} else {
			for _, ct := range m.containers {
				m.marked[ct.VMID] = true
			}
			m.flash = fmt.Sprintf("marked all %d", len(m.containers))
		}
	case "c":
		if len(m.marked) == 0 {
			m.flash = "no containers marked (press space to mark)"
			return m, nil
		}
		var ids []int
		for _, ct := range m.containers {
			if m.marked[ct.VMID] {
				ids = append(ids, ct.VMID)
			}
		}
		m.result = watchResult{Action: actionRun, Marked: ids}
		return m, tea.Quit
	case "l":
		if len(m.containers) > 0 {
			m.mode = modeLog
			m.logVMID = m.containers[m.cursor].VMID
			m.logOffset = 0
		}
	case "r":
		m.result = watchResult{Action: actionRefresh}
		return m, tea.Quit
	case "t":
		if len(m.containers) > 0 {
			ct := m.containers[m.cursor]
			if m.toggling[ct.VMID] == "" {
				if ct.WasRunning {
					m.toggling[ct.VMID] = "stopping"
				} else {
					m.toggling[ct.VMID] = "starting"
				}
				return m, doToggle(ct)
			}
		}
	case "q", "esc", "ctrl+c":
		m.result = watchResult{Action: actionQuit}
		return m, tea.Quit
	}
	return m, nil
}

func (m watchModel) updateLog(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	ct := m.byVMID[m.logVMID]
	if ct == nil {
		m.mode = modeList
		return m, nil
	}
	visible := m.logVisibleLines()
	maxOffset := len(ct.Output) - visible
	if maxOffset < 0 {
		maxOffset = 0
	}
	clamp := func(v int) int {
		if v < 0 {
			return 0
		}
		if v > maxOffset {
			return maxOffset
		}
		return v
	}
	switch msg.String() {
	case "up", "k":
		m.logOffset = clamp(m.logOffset + 1)
	case "down", "j":
		m.logOffset = clamp(m.logOffset - 1)
	case "pgup":
		m.logOffset = clamp(m.logOffset + visible)
	case "pgdown", "pgdn":
		m.logOffset = clamp(m.logOffset - visible)
	case "home", "g":
		m.logOffset = maxOffset
	case "end", "G":
		m.logOffset = 0
	case "q", "esc", "l":
		m.mode = modeList
	case "ctrl+c":
		m.result = watchResult{Action: actionQuit}
		return m, tea.Quit
	}
	return m, nil
}

func (m watchModel) logVisibleLines() int {
	v := m.height - 5 // title + border top/bottom + hint + margin
	if v < 5 {
		v = 5
	}
	return v
}

func (m watchModel) View() string {
	if m.mode == modeLog {
		return m.viewLog()
	}
	return m.viewList()
}

func (m watchModel) viewList() string {
	inner := m.width - 4
	if inner < 50 {
		inner = 50
	}
	const markCol = 2
	nodeW := 0
	if m.multiNode {
		nodeW = colNode + 2
	}
	wOut := inner - 2 - markCol - 2 - colVMID - colName - colOS - colStatus - 8 - nodeW
	if wOut < 8 {
		wOut = 8
	}

	hdr := "  " + padRight(" ", markCol) + "  " +
		padRight("VMID", colVMID) + "  " +
		padRight("Name", colName) + "  " +
		padRight("OS", colOS) + "  "
	if m.multiNode {
		hdr += padRight("Node", colNode) + "  "
	}
	hdr += padRight("Status", colStatus) + "  " + "Output"
	header := styleHeader.Render(hdr)
	sep := styleDim.Render(strings.Repeat("─", inner))

	lines := []string{header, sep}
	for i, ct := range m.containers {
		cur := "  "
		if i == m.cursor {
			cur = styleCursor.Render("▶ ")
		}

		mark := " "
		if m.marked[ct.VMID] {
			mark = styleGreen.Render("✓")
		}

		var statusStr string
		if state := m.toggling[ct.VMID]; state != "" {
			statusStr = styleYellow.Render(padRight("⟳ "+state, colStatus))
		} else if ct.WasRunning {
			statusStr = styleCyan.Render(padRight("● running", colStatus))
		} else {
			statusStr = styleDim.Render(padRight("○ stopped", colStatus))
		}

		row := cur + padRight(mark, markCol) + "  " +
			padRight(strconv.Itoa(ct.VMID), colVMID) + "  " +
			padRight(ct.Name, colName) + "  " +
			padRight(ct.OSType, colOS) + "  "
		if m.multiNode {
			row += padRight(ct.Node, colNode) + "  "
		}
		row += statusStr + "  " + styleDim.Render(truncate(ct.LastLine, wOut))

		if i == m.cursor {
			row = styleBold.Render(row)
		}
		lines = append(lines, row)
	}

	streaming := 0
	for _, c := range m.containers {
		if c.WasRunning {
			streaming++
		}
	}
	titleStr := fmt.Sprintf("pctx — %d containers   %d streaming", len(m.containers), streaming)
	if n := len(m.marked); n > 0 {
		titleStr += fmt.Sprintf("   %s %d", styleGreen.Render("✓"), n)
	}
	title := styleTitle.Render(titleStr)
	box := styleBorder.Width(inner).Render(strings.Join(lines, "\n"))

	hint1 := styleDim.Render("  ↑↓/jk navigate   enter shell   space mark   a mark all   c run on marked")
	hint2 := styleDim.Render("  l logs   t start/stop   r refresh   q quit")
	out := title + "\n" + box + "\n" + hint1 + "\n" + hint2 + "\n"
	if m.flash != "" {
		out += styleYellow.Render("  "+m.flash) + "\n"
	}
	return out
}

func (m watchModel) viewLog() string {
	ct := m.byVMID[m.logVMID]
	if ct == nil {
		return ""
	}
	inner := m.width - 4
	if inner < 50 {
		inner = 50
	}
	visible := m.logVisibleLines()

	total := len(ct.Output)
	end := total - m.logOffset
	if end < 0 {
		end = 0
	}
	start := end - visible
	if start < 0 {
		start = 0
	}
	view := ct.Output[start:end]

	if len(view) == 0 {
		view = []string{styleDim.Render("(no output yet — waiting for log lines…)")}
	}

	var titleParts []string
	titleParts = append(titleParts, fmt.Sprintf("pctx — %d (%s)", ct.VMID, ct.Name))
	if ct.WasRunning {
		titleParts = append(titleParts, styleCyan.Render("● running"))
	} else {
		titleParts = append(titleParts, styleDim.Render("○ stopped"))
	}
	titleParts = append(titleParts, ct.OSType)
	if m.multiNode {
		titleParts = append(titleParts, ct.Node)
	}
	titleParts = append(titleParts, fmt.Sprintf("%d lines", total))
	if m.logOffset > 0 {
		titleParts = append(titleParts, styleYellow.Render(fmt.Sprintf("scrolled +%d", m.logOffset)))
	} else {
		titleParts = append(titleParts, styleGreen.Render("tail"))
	}
	title := styleTitle.Render(strings.Join(titleParts, "  ·  "))

	box := styleBorder.Width(inner).Render(strings.Join(view, "\n"))
	hint := styleDim.Render("  ↑↓/jk scroll   pgup/pgdn page   g top   G bottom   esc back")
	return title + "\n" + box + "\n" + hint + "\n"
}

func streamLogs(ct *Container, eventCh chan<- event, ctx context.Context, wg *sync.WaitGroup) {
	defer wg.Done()
	if !ct.WasRunning {
		return
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return
	}
	cmd := ct.pctExec(ctx, "/bin/sh", "-c", getLogCmd(ct.OSType))
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		pw.Close()
		pr.Close()
		return
	}
	pw.Close()

	// lxc-attach (spawned by pct exec) may inherit the pipe write-end and
	// outlive the pct exec process. Force-close the read side on cancellation
	// so scanner.Scan() unblocks immediately instead of blocking wg.Wait().
	var closeOnce sync.Once
	closePr := func() { closeOnce.Do(func() { pr.Close() }) }
	defer closePr()
	go func() {
		<-ctx.Done()
		closePr()
	}()

	scanner := bufio.NewScanner(pr)
	for scanner.Scan() {
		select {
		case eventCh <- event{Kind: evOutput, VMID: ct.VMID, Line: scanner.Text()}:
		case <-ctx.Done():
			return
		}
	}
	cmd.Wait()
}

func runWatcher(containers []*Container, multiNode bool) watchResult {
	fd := int(os.Stdin.Fd())
	savedState, _ := term.GetState(fd)
	defer func() {
		if savedState != nil {
			term.Restore(fd, savedState)
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	eventCh := make(chan event, 256)

	var wg sync.WaitGroup
	for _, ct := range containers {
		wg.Add(1)
		go streamLogs(ct, eventCh, ctx, &wg)
	}

	p := tea.NewProgram(newWatchModel(containers, eventCh, multiNode), tea.WithOutput(os.Stderr))
	result, _ := p.Run()
	cancel()
	wg.Wait()

	return result.(watchModel).result
}

// ── PCT / cluster helpers ─────────────────────────────────────────────────────

func localNodeName() string {
	out, err := exec.Command("hostname", "-s").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// discoverAllContainers uses pvesh to list containers across the whole cluster.
// Falls back to local pct list when pvesh fails or returns nothing useful
// (standalone node with no cluster).
func discoverAllContainers() ([]map[string]string, error) {
	out, err := exec.Command("pvesh", "get", "/cluster/resources", "--output-format", "json").Output()
	if err == nil {
		type res struct {
			VMID   int    `json:"vmid"`
			Name   string `json:"name"`
			Status string `json:"status"`
			Node   string `json:"node"`
			Type   string `json:"type"`
		}
		var resources []res
		if jsonErr := json.Unmarshal(out, &resources); jsonErr == nil {
			var rows []map[string]string
			for _, r := range resources {
				if r.Type != "lxc" {
					continue
				}
				rows = append(rows, map[string]string{
					"vmid":   strconv.Itoa(r.VMID),
					"name":   r.Name,
					"status": r.Status,
					"node":   r.Node,
				})
			}
			if len(rows) > 0 {
				return rows, nil
			}
		}
	}

	// Fallback: single node
	out, err = exec.Command("pct", "list").Output()
	if err != nil {
		return nil, fmt.Errorf("pct list: %w", err)
	}
	var rows []map[string]string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n")[1:] {
		fields := strings.Fields(line)
		if len(fields) >= 3 {
			rows = append(rows, map[string]string{
				"vmid":   fields[0],
				"status": fields[1],
				"name":   fields[2],
				"node":   localNode,
			})
		}
	}
	return rows, nil
}

func pctOSType(ct *Container) string {
	var out []byte
	var err error
	if ct.isLocal() {
		out, err = exec.Command("pct", "config", strconv.Itoa(ct.VMID)).Output()
	} else {
		out, err = exec.Command("ssh", ct.Node, "pct", "config", strconv.Itoa(ct.VMID)).Output()
	}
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

func pctWaitRunning(ct *Container, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var out []byte
		var err error
		if ct.isLocal() {
			out, err = exec.Command("pct", "status", strconv.Itoa(ct.VMID)).Output()
		} else {
			out, err = exec.Command("ssh", ct.Node, "pct", "status", strconv.Itoa(ct.VMID)).Output()
		}
		if err == nil && strings.Contains(string(out), "running") {
			return true
		}
		time.Sleep(time.Second)
	}
	return false
}

// ── Runner goroutines ─────────────────────────────────────────────────────────

func executeOnce(
	ct *Container,
	command string,
	noStart bool,
	eventCh chan<- event,
	ctx context.Context,
) (success bool, startedByUs bool) {
	vmid := ct.VMID
	send := func(status Status, line string) {
		eventCh <- event{Kind: evUpdate, VMID: vmid, Status: status, Line: line}
	}
	sendOut := func(line string) {
		eventCh <- event{Kind: evOutput, VMID: vmid, Line: line}
	}

	if !ct.WasRunning {
		if noStart {
			send(StatusSkipped, "stopped (--no-start)")
			return true, false
		}
		send(StatusStarting, "starting container…")
		var startErr error
		if ct.isLocal() {
			startErr = exec.CommandContext(ctx, "pct", "start", strconv.Itoa(vmid)).Run()
		} else {
			startErr = exec.CommandContext(ctx, "ssh", ct.Node, "pct", "start", strconv.Itoa(vmid)).Run()
		}
		if startErr != nil {
			send(StatusFailed, "pct start failed: "+startErr.Error())
			sendOut("pct start: " + startErr.Error())
			return false, false
		}
		startedByUs = true
		if !pctWaitRunning(ct, 60*time.Second) {
			send(StatusFailed, "timeout: container did not start")
			sendOut("timeout waiting for container to become running")
			cleanupStop(ct, eventCh)
			return false, false
		}
		time.Sleep(2 * time.Second)
	}

	send(StatusRunning, "")

	pr, pw, err := os.Pipe()
	if err != nil {
		send(StatusFailed, "internal pipe error")
		if startedByUs {
			cleanupStop(ct, eventCh)
		}
		return false, startedByUs
	}

	cmd := ct.pctExec(ctx, "/bin/sh", "-c", command)
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		pw.Close()
		pr.Close()
		send(StatusFailed, "exec failed: "+err.Error())
		sendOut("exec: " + err.Error())
		if startedByUs {
			cleanupStop(ct, eventCh)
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
		cleanupStop(ct, eventCh)
	}

	if execErr != nil {
		if ctx.Err() != nil {
			send(StatusSkipped, "aborted")
			return true, startedByUs
		}
		send(StatusFailed, fmt.Sprintf("exit error: %v", execErr))
		return false, startedByUs
	}

	send(StatusDone, "completed")
	return true, startedByUs
}

func cleanupStop(ct *Container, eventCh chan<- event) {
	eventCh <- event{Kind: evUpdate, VMID: ct.VMID, Status: StatusStopping, Line: "stopping container…"}
	if ct.isLocal() {
		exec.Command("pct", "stop", strconv.Itoa(ct.VMID)).Run() //nolint
	} else {
		exec.Command("ssh", ct.Node, "pct", "stop", strconv.Itoa(ct.VMID)).Run() //nolint
	}
}

func runContainer(
	ct *Container,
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

	sem <- struct{}{}
	defer func() { <-sem }()

	if command == "" {
		eventCh <- event{Kind: evUpdate, VMID: ct.VMID, Status: StatusSkipped, Line: "no --update command for ostype '" + ct.OSType + "'"}
		return
	}

	for {
		if atomic.LoadInt32(abortFlag) != 0 {
			eventCh <- event{Kind: evUpdate, VMID: ct.VMID, Status: StatusSkipped, Line: "aborted"}
			return
		}

		ok, _ := executeOnce(ct, command, noStart, eventCh, ctx)
		if ok {
			return
		}

		failureMu.Lock()

		if atomic.LoadInt32(abortFlag) != 0 {
			failureMu.Unlock()
			eventCh <- event{Kind: evUpdate, VMID: ct.VMID, Status: StatusSkipped, Line: "aborted"}
			return
		}

		eventCh <- event{Kind: evFailure, VMID: ct.VMID}
		response := <-responseCh
		failureMu.Unlock()

		switch response {
		case "retry":
			eventCh <- event{Kind: evOutput, VMID: ct.VMID, Line: "--- retrying ---"}
			continue
		case "abort":
			atomic.StoreInt32(abortFlag, 1)
			eventCh <- event{Kind: evUpdate, VMID: ct.VMID, Status: StatusSkipped, Line: "aborted"}
			return
		default:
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

// ── Discovery (extracted so refresh can reuse it) ─────────────────────────────

// discover runs full container discovery: pvesh/pct list, --exclude filter,
// parallel OS type fetch, then --group filter. Returns (containers, multiNode).
func discover(excludeSet map[int]bool, group string) ([]*Container, bool, error) {
	rows, err := discoverAllContainers()
	if err != nil {
		return nil, false, err
	}
	var proto []*Container
	for _, row := range rows {
		vmid := mustAtoi(row["vmid"])
		if excludeSet[vmid] {
			continue
		}
		proto = append(proto, &Container{
			VMID:       vmid,
			Name:       row["name"],
			Node:       row["node"],
			WasRunning: row["status"] == "running",
		})
	}

	var wgDiscover sync.WaitGroup
	for _, ct := range proto {
		wgDiscover.Add(1)
		go func(ct *Container) {
			defer wgDiscover.Done()
			ct.OSType = pctOSType(ct)
		}(ct)
	}
	wgDiscover.Wait()

	var containers []*Container
	for _, ct := range proto {
		if group != "" && ct.OSType != group {
			continue
		}
		containers = append(containers, ct)
	}

	nodeSet := make(map[string]struct{})
	for _, ct := range containers {
		nodeSet[ct.Node] = struct{}{}
	}
	return containers, len(nodeSet) > 1, nil
}

// ── Broadcast runner (extracted so watcher's "run on marked" can reuse it) ────

// runBroadcast executes the given command (or update preset) on the supplied
// containers and renders the live dashboard. Containers' Status/Output are
// updated in place. Returns when all containers finish or user aborts.
func runBroadcast(containers []*Container, command string, doUpdate, noStart bool, concurrency int, multiNode bool) {
	getCmd := func(ostype string) string {
		if doUpdate {
			return updateCmds[ostype]
		}
		return command
	}

	// Reset prior state in case these containers were just used by another run
	for _, ct := range containers {
		ct.Status = StatusPending
		ct.LastLine = ""
		ct.Output = nil
	}

	eventCh := make(chan event, 256)
	responseCh := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var abortFlag int32
	var failureMu sync.Mutex
	var wg sync.WaitGroup

	limit := concurrency
	if limit <= 0 || limit > len(containers) {
		limit = len(containers)
	}
	sem := make(chan struct{}, limit)

	for _, ct := range containers {
		wg.Add(1)
		go runContainer(ct, getCmd(ct.OSType), noStart, eventCh, responseCh, &failureMu, &abortFlag, &wg, ctx, sem)
	}

	go func() {
		wg.Wait()
		eventCh <- event{Kind: evAllDone}
	}()

	go func() {
		for {
			if atomic.LoadInt32(&abortFlag) != 0 {
				cancel()
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
	}()

	m := newModel(containers, eventCh, responseCh, multiNode)
	p := tea.NewProgram(m, tea.WithOutput(os.Stderr))
	finalModel, err := p.Run()
	if err != nil {
		fmt.Fprintf(os.Stderr, "TUI error: %v\n", err)
		return
	}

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
		fmt.Println(styleRed.Render(fmt.Sprintf("── %d (%s) — full output ──", ct.VMID, ct.Name)))
		if len(ct.Output) > 0 {
			fmt.Println(styleFailPanel.Render(strings.Join(ct.Output, "\n")))
		} else {
			fmt.Println(styleDim.Render("  (no output captured)"))
		}
	}
}

// openShell launches an interactive shell into a container and waits for it to
// exit. If startedByUs is true, the container is stopped after the shell exits.
func openShell(ct *Container, startedByUs bool) {
	vmid := ct.VMID
	var shellCmd string
	if ct.isLocal() {
		if startedByUs {
			shellCmd = fmt.Sprintf("stty sane && pct enter %d; pct stop %d", vmid, vmid)
		} else {
			shellCmd = fmt.Sprintf("stty sane && pct enter %d", vmid)
		}
	} else {
		if startedByUs {
			shellCmd = fmt.Sprintf("stty sane && ssh -t %s pct enter %d; ssh %s pct stop %d",
				ct.Node, vmid, ct.Node, vmid)
		} else {
			shellCmd = fmt.Sprintf("stty sane && ssh -t %s pct enter %d", ct.Node, vmid)
		}
	}
	sh := exec.Command("/bin/sh", "-c", shellCmd)
	sh.Stdin = os.Stdin
	sh.Stdout = os.Stdout
	sh.Stderr = os.Stderr
	sh.Run() //nolint
}

// promptStartIfStopped asks the user whether to start a stopped container.
// Returns (proceed, startedByUs). proceed=false means the user said no.
func promptStartIfStopped(ct *Container) (bool, bool) {
	if ct.WasRunning {
		return true, false
	}
	fmt.Printf("\n%s (%d) is stopped. Start it? [Y/n]  ", ct.Name, ct.VMID)
	var reply string
	fmt.Scanln(&reply)
	if strings.ToLower(strings.TrimSpace(reply)) == "n" {
		return false, false
	}
	fmt.Println(styleDim.Render("Starting " + ct.Name + "…"))
	var startErr error
	if ct.isLocal() {
		startErr = exec.Command("pct", "start", strconv.Itoa(ct.VMID)).Run()
	} else {
		startErr = exec.Command("ssh", ct.Node, "pct", "start", strconv.Itoa(ct.VMID)).Run()
	}
	if startErr != nil {
		fmt.Fprintf(os.Stderr, "failed to start: %v\n", startErr)
		return false, false
	}
	if !pctWaitRunning(ct, 60*time.Second) {
		fmt.Fprintln(os.Stderr, "timeout waiting for container to start")
		return false, false
	}
	time.Sleep(time.Second)
	ct.WasRunning = true
	return true, true
}

// promptCommand reads one line from stdin for the marked-set command prompt.
func promptCommand(n int) string {
	fmt.Printf("\nCommand to run on %d container(s) (empty to cancel): ", n)
	reader := bufio.NewReader(os.Stdin)
	line, _ := reader.ReadString('\n')
	return strings.TrimSpace(line)
}

// ── Main ─────────────────────────────────────────────────────────────────────

func main() {
	var (
		configPath  = flag.String("config", defaultConfigPath, "path to config file")
		doUpdate    = flag.Bool("update", false, "run OS-appropriate update commands (no cache left behind)")
		group       = flag.String("group", "", "only target containers of this OS type (e.g. alpine, debian)")
		noStart     = flag.Bool("no-start", false, "skip stopped containers instead of starting them")
		concurrency = flag.Int("concurrency", 0, "max containers to run at once (0 = unlimited)")
		shellVMID   = flag.Int("shell", 0, "open a shell directly in this VMID, bypassing the watcher (for debugging)")
		exclude     intList
	)
	flag.Var(&exclude, "exclude", "comma-separated VMIDs to skip (repeatable)")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: pctx [flags] [command]\n\n")
		fmt.Fprintf(os.Stderr, "Run a command on all LXC containers in parallel.\n\n")
		fmt.Fprintf(os.Stderr, "Examples:\n")
		fmt.Fprintf(os.Stderr, "  pctx                                  interactive watcher (multi-select, shell, logs)\n")
		fmt.Fprintf(os.Stderr, "  pctx --update                         smart update all containers\n")
		fmt.Fprintf(os.Stderr, "  pctx --group alpine --update          update only alpine containers\n")
		fmt.Fprintf(os.Stderr, "  pctx --exclude 101,105 --update       skip containers 101 and 105\n")
		fmt.Fprintf(os.Stderr, "  pctx \"systemctl restart myservice\"     custom command on all containers\n\n")
		fmt.Fprintf(os.Stderr, "Flags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	localNode = localNodeName()

	if *shellVMID != 0 {
		vmid := *shellVMID
		if err := syscall.Exec("/bin/sh", []string{"sh", "-c", fmt.Sprintf("pct enter %d", vmid)}, os.Environ()); err != nil {
			fmt.Fprintf(os.Stderr, "exec failed: %v\n", err)
			os.Exit(1)
		}
		return
	}

	cfg := loadConfig(*configPath)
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

	excludeSet := make(map[int]bool, len(exclude))
	for _, id := range exclude {
		excludeSet[id] = true
	}

	fmt.Println(styleDim.Render("Discovering containers…"))
	containers, multiNode, err := discover(excludeSet, *group)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	if len(containers) == 0 {
		fmt.Println("No containers matched the filters.")
		os.Exit(0)
	}

	// ── Watcher mode (no command given) ───────────────────────────────────────
	if !*doUpdate && command == "" {
		for {
			res := runWatcher(containers, multiNode)
			switch res.Action {
			case actionQuit:
				fmt.Println(styleDim.Render("Cancelled."))
				return

			case actionShell:
				var selected *Container
				for _, c := range containers {
					if c.VMID == res.VMID {
						selected = c
						break
					}
				}
				if selected == nil {
					continue
				}
				proceed, startedByUs := promptStartIfStopped(selected)
				if !proceed {
					continue
				}
				openShell(selected, startedByUs)
				if startedByUs {
					selected.WasRunning = false
				}

			case actionRefresh:
				fmt.Println(styleDim.Render("Refreshing…"))
				newCts, newMulti, err := discover(excludeSet, *group)
				if err != nil {
					fmt.Fprintf(os.Stderr, "refresh failed: %v\n", err)
					continue
				}
				if len(newCts) == 0 {
					fmt.Println("No containers matched the filters.")
					return
				}
				containers, multiNode = newCts, newMulti

			case actionRun:
				if len(res.Marked) == 0 {
					continue
				}
				subset := make([]*Container, 0, len(res.Marked))
				markedSet := make(map[int]bool, len(res.Marked))
				for _, id := range res.Marked {
					markedSet[id] = true
				}
				for _, c := range containers {
					if markedSet[c.VMID] {
						subset = append(subset, c)
					}
				}
				cmd := promptCommand(len(subset))
				if cmd == "" {
					fmt.Println(styleDim.Render("Cancelled."))
					continue
				}
				fmt.Println()
				runBroadcast(subset, cmd, false, *noStart, *concurrency, multiNode)
				fmt.Println()
				fmt.Print(styleDim.Render("Press enter to return to the watcher…"))
				bufio.NewReader(os.Stdin).ReadString('\n')
			}
		}
	}

	// ── Broadcast mode (--update or explicit command) ─────────────────────────
	running := 0
	for _, c := range containers {
		if c.WasRunning {
			running++
		}
	}
	title := fmt.Sprintf("pctx — %d container(s)   %d running, %d stopped",
		len(containers), running, len(containers)-running)
	fmt.Println()
	fmt.Println(renderTable(containers, 100, title, multiNode))
	fmt.Println()
	fmt.Printf("Run on %d container(s)? [Y/n]  ", len(containers))

	var reply string
	fmt.Scanln(&reply)
	if r := strings.ToLower(strings.TrimSpace(reply)); r != "" && r != "y" {
		fmt.Println(styleDim.Render("Cancelled."))
		os.Exit(0)
	}
	fmt.Println()

	runBroadcast(containers, command, *doUpdate, *noStart, *concurrency, multiNode)
}

func mustAtoi(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		panic(err)
	}
	return n
}

package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

type Step struct {
	Title   string `json:"title"`
	Command string `json:"command"`
	Done    bool   `json:"-"`
	Marked  bool   `json:"-"`
	Running bool   `json:"-"`
	Failed  bool   `json:"-"`
}

// Config structure for config.json (including git_username, editor and tasks)
type Config struct {
	VoidPackagesPath string `json:"void_packages_path"`
	GitUsername      string `json:"git_username"`
	Editor           string `json:"editor"`
	Tasks            []Step `json:"tasks"`
}

// Progress stores completed task titles for one package.
type Progress struct {
	Package   string          `json:"package"`
	Completed map[string]bool `json:"completed"`
}

// progressDir returns the per-user configuration directory for progress files.
func progressDir() (string, error) {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		var err error
		base, err = os.UserConfigDir()
		if err != nil {
			return "", err
		}
	}
	return filepath.Join(base, "ts-update-wizard", "progress"), nil
}

// progressFile returns the progress filename for a package.
// Restrict the name to a single path component to prevent path traversal.
func progressFile(pkgName string) (string, error) {
	clean := filepath.Base(filepath.Clean(pkgName))
	if clean == "." || clean == string(filepath.Separator) || clean != pkgName {
		return "", fmt.Errorf("invalid package name: %q", pkgName)
	}
	dir, err := progressDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, clean+".json"), nil
}

func loadProgress(pkgName string, steps []Step) error {
	path, err := progressFile(pkgName)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}

	var progress Progress
	if err := json.Unmarshal(data, &progress); err != nil {
		return fmt.Errorf("could not read progress for %s: %w", pkgName, err)
	}
	for i := range steps {
		steps[i].Done = progress.Completed[steps[i].Title]
	}
	return nil
}

func saveProgress(pkgName string, steps []Step) error {
	path, err := progressFile(pkgName)
	if err != nil {
		return err
	}
	completed := make(map[string]bool)
	for _, step := range steps {
		if step.Done {
			completed[step.Title] = true
		}
	}

	data, err := json.MarshalIndent(Progress{
		Package: pkgName, Completed: completed,
	}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}

	// Write atomically so an interrupted save cannot corrupt the progress file.
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func clearPackageProgress(pkgName string) error {
	path, err := progressFile(pkgName)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func clearAllProgress() error {
	dir, err := progressDir()
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return nil
}

type model struct {
	pkgName        string
	config         Config
	currentVersion string
	updateStatus   string
	steps          []Step
	cursor         int
	logs           map[int]string
	message        string
	events         chan tea.Msg
	width          int
	height         int
}

var (
	titleStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("205")).Bold(true)
	versionStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("246")).Italic(true)
	cursorStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("99")).Bold(true)
	doneStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("42")).Strikethrough(true)
	normalStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("252"))
	helpStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("241")).Italic(true)
	boxStyle       = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).Padding(0, 2).BorderForeground(lipgloss.Color("63"))
	outputBoxStyle = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).Padding(0, 2).BorderForeground(lipgloss.Color("39"))
	statusBoxStyle = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).Padding(0, 2).BorderForeground(lipgloss.Color("214"))
)

type outputLineMsg struct {
	idx  int
	line string
}
type updateCheckFinishedMsg struct {
	output string
	err    error
}
type execFinishedMsg struct {
	idx int
	err error
}

// chanMsg wraps messages coming from background goroutines,
// so only those re-arm the channel listener.
type chanMsg struct{ inner tea.Msg }

// Load config file and parse tasks with variable substitution
func loadConfig(pkgName string) Config {
	defaultPath := "./void-packages"
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}

	appDir := filepath.Dir(exe)
	configPath := filepath.Join(appDir, "config.json")

	file, err := os.Open(configPath)
	if err != nil {
		return Config{
			VoidPackagesPath: defaultPath,
			GitUsername:      "your-username",
			Editor:           "nano",
			Tasks: []Step{
				{Title: "Binary Bootstrap", Command: fmt.Sprintf("cd %s && ./xbps-src binary-bootstrap", defaultPath)},
			},
		}
	}
	defer file.Close()

	var cfg Config
	decoder := json.NewDecoder(file)
	if err := decoder.Decode(&cfg); err != nil || cfg.VoidPackagesPath == "" {
		cfg.VoidPackagesPath = defaultPath
	}
	if cfg.GitUsername == "" {
		cfg.GitUsername = "your-username"
	}

	// Determine editor: config.json -> $EDITOR -> fallback (nano)
	editor := cfg.Editor
	if editor == "" {
		editor = os.Getenv("EDITOR")
		if editor == "" {
			editor = "nano"
		}
	}

	// Fallback if no tasks defined in json
	if len(cfg.Tasks) == 0 {
		cfg.Tasks = []Step{
			{Title: "Binary Bootstrap", Command: fmt.Sprintf("cd %s && ./xbps-src binary-bootstrap", cfg.VoidPackagesPath)},
		}
	}

	// Replace placeholders ({{repo}}, {{pkg}}, {{git_username}}, and {{editor}}) in all tasks
	for i := range cfg.Tasks {
		cmd := cfg.Tasks[i].Command
		cmd = strings.ReplaceAll(cmd, "{{repo}}", cfg.VoidPackagesPath)
		cmd = strings.ReplaceAll(cmd, "{{pkg}}", pkgName)
		cmd = strings.ReplaceAll(cmd, "{{git_username}}", cfg.GitUsername)
		cmd = strings.ReplaceAll(cmd, "{{editor}}", editor)
		cfg.Tasks[i].Command = cmd
	}

	return cfg
}

// Reads the current version from the void-packages template if available
func parseTemplateVersion(cfg Config, pkgName string) string {
	templatePath := filepath.Join(cfg.VoidPackagesPath, "srcpkgs", pkgName, "template")

	file, err := os.Open(templatePath)
	if err != nil {
		return "unknown"
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "version=") {
			parts := strings.SplitN(line, "=", 2)
			if len(parts) == 2 {
				return strings.Trim(parts[1], `"'`)
			}
		}
	}

	if scanErr := scanner.Err(); scanErr != nil {
		return "unknown"
	}

	return "unknown"
}

func initialModel(pkgName string) model {
	p := pkgName
	if p == "" {
		p = "<pkgname>"
	}

	cfg := loadConfig(p)
	detectedVersion := parseTemplateVersion(cfg, p)
	progressErr := loadProgress(p, cfg.Tasks)

	return model{
		pkgName:        p,
		config:         cfg,
		currentVersion: detectedVersion,
		updateStatus:   "Checking...",
		steps:          cfg.Tasks,
		logs:           make(map[int]string),
		events:         make(chan tea.Msg, 256),
		width:          80,
		message:        progressLoadMessage(progressErr),
	}
}

func progressLoadMessage(err error) string {
	if err != nil {
		return fmt.Sprintf("Progress could not be loaded: %v", err)
	}
	return "Progress loaded"
}

// Automatically check for updates on startup in the background
func checkUpdatesCmd(cfg Config, pkgName string) tea.Cmd {
	return func() tea.Msg {
		repoDir := cfg.VoidPackagesPath
		if _, err := os.Stat(repoDir); os.IsNotExist(err) {
			return updateCheckFinishedMsg{output: "", err: fmt.Errorf("repo not cloned")}
		}
		cmdStr := fmt.Sprintf("cd %s && ./xbps-src update-check %s", repoDir, pkgName)
		cmd := exec.Command("bash", "-c", cmdStr)
		cmd.Env = append(os.Environ(), "PYTHONUNBUFFERED=1")
		outBytes, err := cmd.CombinedOutput()
		return updateCheckFinishedMsg{output: string(outBytes), err: err}
	}
}

func (m model) Init() tea.Cmd {
	return tea.Batch(
		checkUpdatesCmd(m.config, m.pkgName),
		waitForEvent(m.events),
	)
}

// isInteractive reports whether a command needs direct terminal access
// (editors, xi installs, sudo) and therefore cannot run in the background.
func isInteractive(cmdStr string) bool {
	for _, s := range []string{"nano", "hx", "vim", "vi", "micro", "emacs", "xi ", "sudo", "xbps-install "} {
		if strings.Contains(cmdStr, s) {
			return true
		}
	}
	return false
}

func (m *model) startBackground(idx int) {
	m.steps[idx].Running = true
	m.steps[idx].Failed = false
	m.logs[idx] = ""
	go runCommandAndStream(idx, m.steps[idx].Command, m.events)
}

func (m *model) handleTaskMsg(msg tea.Msg) {
	switch msg := msg.(type) {
	case outputLineMsg:
		log := m.logs[msg.idx] + msg.line
		lines := strings.Split(strings.TrimRight(log, "\n"), "\n")
		if len(lines) > 12 {
			lines = lines[len(lines)-12:]
		}
		m.logs[msg.idx] = strings.Join(lines, "\n") + "\n"

	case execFinishedMsg:
		step := &m.steps[msg.idx]
		step.Running = false
		if msg.err != nil {
			step.Failed = true
			m.message = fmt.Sprintf("%s failed: %v", step.Title, msg.err)
			return
		}
		step.Done = true
		m.message = fmt.Sprintf("%s finished successfully", step.Title)
		if err := saveProgress(m.pkgName, m.steps); err != nil {
			m.message = fmt.Sprintf("%s succeeded, but progress could not be saved: %v", step.Title, err)
		}
		m.currentVersion = parseTemplateVersion(m.config, m.pkgName)
	}
}

// Background worker: runs the command and pushes output lines and the
// final result into the shared event channel.
func runCommandAndStream(idx int, command string, ch chan<- tea.Msg) {
	cmd := exec.Command("bash", "-c", command)
	cmd.Env = append(os.Environ(), "PYTHONUNBUFFERED=1")

	r, w := io.Pipe()
	cmd.Stdout = w
	cmd.Stderr = w

	if err := cmd.Start(); err != nil {
		w.Close()
		ch <- chanMsg{execFinishedMsg{idx: idx, err: err}}
		return
	}

	waitErr := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		w.Close()
		waitErr <- err
	}()

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		ch <- chanMsg{outputLineMsg{idx: idx, line: scanner.Text() + "\n"}}
	}
	if scanErr := scanner.Err(); scanErr != nil {
		ch <- chanMsg{outputLineMsg{idx: idx, line: fmt.Sprintf("[Scanner Error: %v]\n", scanErr)}}
		_, _ = io.Copy(io.Discard, r) // keep draining so Wait() cannot block
	}

	ch <- chanMsg{execFinishedMsg{idx: idx, err: <-waitErr}}
}

// Waits for the next event from any background task without blocking the TUI loop
func waitForEvent(ch <-chan tea.Msg) tea.Cmd {
	return func() tea.Msg { return <-ch }
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m, nil

	case updateCheckFinishedMsg:
		out := strings.TrimSpace(msg.output)
		if msg.err != nil || out == "" {
			m.updateStatus = "Up to date"
		} else {
			lines := strings.Split(out, "\n")
			m.updateStatus = strings.TrimSpace(lines[len(lines)-1])
		}
		return m, nil

	case chanMsg:
		m.handleTaskMsg(msg.inner)
		return m, waitForEvent(m.events)

	case execFinishedMsg: // from tea.ExecProcess (interactive tasks)
		m.handleTaskMsg(msg)
		return m, nil

	case tea.KeyMsg:
		m.message = ""
		switch msg.String() {
		case "ctrl+c", "q":
			return m, tea.Quit
		case "up", "k":
			if m.cursor > 0 {
				m.cursor--
			}
		case "down", "j":
			if m.cursor < len(m.steps)-1 {
				m.cursor++
			}
		case " ", "enter":
			m.steps[m.cursor].Done = !m.steps[m.cursor].Done
			if err := saveProgress(m.pkgName, m.steps); err != nil {
				m.message = fmt.Sprintf("Could not save progress: %v", err)
			} else {
				m.message = "Progress saved"
			}
		case "m":
			m.steps[m.cursor].Marked = !m.steps[m.cursor].Marked
		case "M":
			for i := range m.steps {
				m.steps[i].Marked = false
			}
			m.message = "Marks cleared"
		case "c":
			if err := clearPackageProgress(m.pkgName); err != nil {
				m.message = fmt.Sprintf("Could not clear package progress: %v", err)
			} else {
				for i := range m.steps {
					m.steps[i].Done = false
					m.steps[i].Failed = false
				}
				m.message = fmt.Sprintf("Progress for %s cleared", m.pkgName)
			}
		case "C":
			if err := clearAllProgress(); err != nil {
				m.message = fmt.Sprintf("Could not clear all progress: %v", err)
			} else {
				for i := range m.steps {
					m.steps[i].Done = false
					m.steps[i].Failed = false
				}
				m.message = "All saved package progress cleared"
			}
		case "r":
			idx := m.cursor
			if m.steps[idx].Running {
				m.message = "Task is already running"
				return m, nil
			}
			if isInteractive(m.steps[idx].Command) {
				// Hand over the terminal so sudo/xi/editors work properly
				c := exec.Command("bash", "-c", m.steps[idx].Command)
				return m, tea.ExecProcess(c, func(err error) tea.Msg {
					return execFinishedMsg{idx: idx, err: err}
				})
			}
			m.startBackground(idx)
			m.message = "Running..."
		case "R":
			started, skipped := 0, 0
			for i := range m.steps {
				if !m.steps[i].Marked || m.steps[i].Running {
					continue
				}
				if isInteractive(m.steps[i].Command) {
					skipped++
					continue
				}
				m.steps[i].Marked = false
				m.startBackground(i)
				started++
			}
			switch {
			case started == 0 && skipped == 0:
				m.message = "No tasks marked (use [m] to mark)"
			case skipped > 0:
				m.message = fmt.Sprintf("Started %d task(s) in parallel, skipped %d interactive (run with [r])", started, skipped)
			default:
				m.message = fmt.Sprintf("Started %d task(s) in parallel", started)
			}
		}
	}
	return m, nil
}

func (m model) View() string {
	var sb strings.Builder

	boxWidth := m.width - 4
	if boxWidth < 40 {
		boxWidth = 40
	}

	titleLine := fmt.Sprintf(" Void Linux Package Update Wizard: [%s]", m.pkgName)
	sb.WriteString(titleStyle.Render(titleLine))
	sb.WriteString("\n")

	versionDisplay := m.currentVersion
	if m.updateStatus != "" && m.updateStatus != "Checking..." {
		versionDisplay = fmt.Sprintf("%s (%s)", m.currentVersion, m.updateStatus)
	}
	versionLine := fmt.Sprintf(" Version: %s\n", versionDisplay)
	sb.WriteString(versionStyle.Render(versionLine))
	sb.WriteString("\n")

	for i, step := range m.steps {
		cursor := "  "
		if m.cursor == i {
			cursor = cursorStyle.Render("> ")
		}

		mark := " "
		if step.Marked {
			mark = cursorStyle.Render("*")
		}

		box := "[ ]"
		switch {
		case step.Running:
			box = "[~]"
		case step.Failed:
			box = "[!]"
		case step.Done:
			box = "[x]"
		}

		titleStr := step.Title
		if step.Done {
			titleStr = doneStyle.Render(titleStr)
		} else {
			titleStr = normalStyle.Render(titleStr)
		}

		sb.WriteString(fmt.Sprintf("%s%s%s %s\n", cursor, mark, box, titleStr))
	}

	sb.WriteString("\n")

	styledCmdBox := boxStyle.Width(boxWidth).Render(fmt.Sprintf("Command: %s", m.steps[m.cursor].Command))
	sb.WriteString(styledCmdBox)
	sb.WriteString("\n\n")

	logDisplay := m.logs[m.cursor]
	if logDisplay == "" {
		logDisplay = "(No output yet / ready)"
	}
	styledOutputBox := outputBoxStyle.Width(boxWidth).Render(
		fmt.Sprintf("Live Output (%s):\n%s", m.steps[m.cursor].Title, logDisplay))
	sb.WriteString(styledOutputBox)
	sb.WriteString("\n\n")

	statusText := m.message
	if statusText == "" {
		statusText = "Status: Ready"
	}
	styledStatusBox := statusBoxStyle.Width(boxWidth).Render(statusText)
	sb.WriteString(styledStatusBox)
	sb.WriteString("\n\n")

	sb.WriteString(helpStyle.Render("[↑/↓] Navigate  [Space/Enter] Toggle  [m] Mark  [M] Unmark all  [r] Run  [R] Run marked (parallel)  [c] Clear package  [C] Clear all  [q] Quit"))

	return sb.String()
}

func main() {
	pkg := ""
	if len(os.Args) > 1 {
		pkg = os.Args[1]
	}

	p := tea.NewProgram(initialModel(pkg), tea.WithAltScreen())
	if _, err := p.Run(); err != nil {
		fmt.Printf("Error: %v\n", err)
		os.Exit(1)
	}
}

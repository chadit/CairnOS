package builtins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/chadit/CairnOS/internal/environ"
	"github.com/chadit/CairnOS/pkg/runner"
)

// UsageName is the registry name of the rate-limit reporting runner.
const UsageName = "usage"

// Config keys of the [runner.usage] block. The launcher lists are separate
// because the protocol, not the binary name, decides how a login is read.
const (
	cfgKeyUsageClaude    = "claude"
	cfgKeyUsageCodex     = "codex"
	cfgKeyUsageAgy       = "agy"
	cfgKeyUsageClaudeGap = "claude_gap"

	cfgKeyUsageResetDuePercent = "reset_due_percent"
	cfgKeyUsageResetDueLead    = "reset_due_lead"
)

// Action params.
const (
	paramUsageHost      = "host"
	paramUsageLaunchers = "launchers"
)

// usageResetLayout prints reset times in UTC so two hosts' reports compare
// however either machine's clock is configured.
const usageResetLayout = "2006-01-02 15:04 MST"

// Defaults for a block the operator left out or left partly filled.
const (
	defaultUsageTimeout = 60 * time.Second

	// defaultUsageScriptTimeout bounds a report script that reads every account
	// in turn and writes only at the end. It is sized on the assumption that one
	// account read, a slow login probe included, takes up to about 20 seconds:
	// at that rate five minutes covers about 15 accounts, where the probe's
	// one-minute default would stop the script after the third.
	defaultUsageScriptTimeout = 5 * time.Minute

	// defaultUsageClaudeGap outlasts the roughly 60-second cache described on
	// probeAll, with a few seconds to spare for a slow launcher.
	defaultUsageClaudeGap = 65 * time.Second

	defaultClaudeCommand = "claude"
	defaultCodexCommand  = "codex"

	// A login under a fifth of its week with two days or more to go is one a
	// banked reset can rescue before the week runs dry, the case the alert is for.
	defaultUsageResetDuePercent = 20.0
	defaultUsageResetDueLead    = "48h"
)

// usageFullPercent is the top of the 0-100 scale both CLIs report usage on.
const usageFullPercent = 100.0

// hoursPerDay turns a span into the days a reset-due line reports.
const hoursPerDay = 24

// Classified error codes this runner returns.
const (
	codeUsageUnknownHost     = UsageName + ".unknown_host"
	codeUsageHostNoSSH       = UsageName + ".host_no_ssh"
	codeUsageBadLaunchers    = UsageName + ".bad_" + paramUsageLaunchers
	codeUsageUnknownLauncher = UsageName + ".unknown_launcher"
	codeUsageUnavailable     = UsageName + ".unavailable"
)

// usageHomePrefix is the one relative form a launcher or wrapper may take.
// The host that runs the binary is the only one that knows its own home, so a
// remote launch hands the expansion over rather than doing it here.
const usageHomePrefix = "~/"

// usageLauncherPattern bounds a configured launcher. Nothing a shell acts on is
// in the set, because a remote entry is spliced into a command the login shell
// runs; a leading dash is out too, since ssh would read it as a flag.
var usageLauncherPattern = regexp.MustCompile(`^(~/)?[A-Za-z0-9_.+@/][A-Za-z0-9_.+@/-]*$`)

// UsageHost is one machine this runner can reach. It carries the two
// [host.<name>] keys the launch needs, which keeps the built-in off the config
// package's dependency path the way the source runner stays off internal/source.
type UsageHost struct {
	// SSH is the alias the ssh command connects to.
	SSH string

	// Wrapper is a command on this host the launcher is run through. Empty when
	// the block names none, which runs the launcher directly.
	Wrapper string
}

// UsageSleeper waits for gap or until ctx ends, reporting false when the
// context ended first. It is a seam so a test can exercise the spacing on
// probeAll without spending a real minute on it.
type UsageSleeper func(ctx context.Context, gap time.Duration) bool

// UsageOptions carries the seams the factory fills, each a value the runner
// cannot discover for itself: the host table, the environment PATH and HOME
// come from, the ssh program, the Codex handshake version, the wait between
// two Claude probes, and the clock a script report's age is read on (nil is
// time.Now).
type UsageOptions struct {
	Hosts   map[string]UsageHost
	Lookup  environ.Lookup
	Sleep   UsageSleeper
	Now     func() time.Time
	SSH     string
	Version string
}

// usageLauncher pairs one configured launcher with the protocol it speaks.
type usageLauncher struct {
	name     string
	protocol string
}

// Usage reports the rate-limit windows of the model CLI logins on this host or
// a configured one. It speaks each CLI's own stdio protocol through the
// operator's launcher, so the launcher owns identity, or with script set reads
// that script's report instead.
//
// Config: timeout plus claude, codex, agy, claude_gap or script, output,
// interval, host. Params: host, launchers.
type Usage struct {
	hosts     map[string]UsageHost
	lookup    environ.Lookup
	sleep     UsageSleeper
	now       func() time.Time
	script    *usageScript
	ssh       string
	version   string
	launchers []usageLauncher
	timeout   time.Duration
	claudeGap time.Duration
	resetDue  usageResetRule
}

// usageResetRule is when a login counts as reset-due: under percent of its
// week left with more than lead to go before the week resets on its own.
type usageResetRule struct {
	lead    time.Duration
	percent float64
}

// UsageReport is one entry per login, naming the host only across an ssh hop.
// Summary, HasErrors and Failures let a workflow post the table, branch on a
// failure, and name failed logins without walking the list.
// WrittenAt and Notice come only from a script's file: when it was written,
// and a warning once that is too long ago to trust.
type UsageReport struct {
	WrittenAt time.Time `json:"written_at,omitzero"`
	Host      string    `json:"host,omitempty"`
	Summary   string    `json:"summary"`
	Notice    string    `json:"notice"`
	Failures  string    `json:"failures"`

	// ResetDue names the logins worth spending a banked reset on, one line
	// each the way Failures names failed ones, and HasResetDue flags it.
	ResetDue    string       `json:"reset_due"`
	Logins      []UsageLogin `json:"logins"`
	HasErrors   bool         `json:"has_errors"`
	HasResetDue bool         `json:"has_reset_due"`
}

// UsageLogin is one launcher's answer. A failed probe fills Error and leaves
// the rest zero, because one dead login must not cost the report the others.
// ReadAt and Score come only from a report file: when the account was read and
// the script's ranking score.
type UsageLogin struct {
	ReadAt   time.Time     `json:"read_at,omitzero"`
	Score    *float64      `json:"score,omitempty"`
	Launcher string        `json:"launcher"`
	Protocol string        `json:"protocol"`
	Plan     string        `json:"plan"`
	Error    string        `json:"error,omitempty"`
	Windows  []UsageWindow `json:"windows"`

	// ResetCredits is the expiry of each banked reset still unexpired, from a
	// report file or a Codex reply. Claude banks none.
	ResetCredits []time.Time `json:"reset_credits,omitempty"`
}

// UsageWindow is one rate-limit window. UsedPercent is the share of the window
// already spent, on a 0-100 scale. ResetsAt is zero when the CLI reports no
// reset time.
type UsageWindow struct {
	ResetsAt    time.Time `json:"resets_at,omitzero"`
	Name        string    `json:"name"`
	UsedPercent float64   `json:"used_percent"`
}

// NewUsage decodes the runner config block. An absent block is the ordinary
// case and yields the two default launchers with the default timeout, so a host
// that never wrote the block still answers for whatever is on its PATH. A block
// with script set reads that script's report and decodes no launchers.
func NewUsage(cfg map[string]any, opts UsageOptions) (*Usage, error) {
	script, err := decodeUsageScript(cfg, opts.Hosts)
	if err != nil {
		return nil, fmt.Errorf(configFailureFormat, UsageName, err)
	}

	fallback := defaultUsageTimeout
	if script != nil {
		fallback = defaultUsageScriptTimeout
	}

	timeout, err := decodeUsageTimeout(cfg, fallback)
	if err != nil {
		return nil, fmt.Errorf(configFailureFormat, UsageName, err)
	}

	resetDue, err := decodeUsageResetRule(cfg)
	if err != nil {
		return nil, fmt.Errorf(configFailureFormat, UsageName, err)
	}

	now := opts.Now
	if now == nil {
		now = time.Now
	}

	usage := &Usage{
		script:   script,
		ssh:      usageSSHCommand(opts.SSH),
		version:  usageVersion(opts.Version),
		hosts:    opts.Hosts,
		lookup:   opts.Lookup,
		sleep:    usageSleeper(opts.Sleep),
		now:      now,
		timeout:  timeout,
		resetDue: resetDue,
	}

	if script != nil {
		return usage, nil
	}

	usage.claudeGap, err = decodeUsageClaudeGap(cfg)
	if err != nil {
		return nil, fmt.Errorf(configFailureFormat, UsageName, err)
	}

	usage.launchers, err = decodeUsageLaunchers(cfg)
	if err != nil {
		return nil, fmt.Errorf(configFailureFormat, UsageName, err)
	}

	return usage, nil
}

// UsageFactory adapts the runner to the registry contract, closing over the
// wiring seams so BuildAll can hand the factory nothing but the config block.
func UsageFactory(opts UsageOptions) runner.Factory {
	return asFactory(func(cfg map[string]any) (*Usage, error) {
		return NewUsage(cfg, opts)
	})
}

// Name implements runner.Runner.
func (*Usage) Name() string { return UsageName }

// Validate implements runner.Runner. A literal host or launcher name is checked
// against config at workflow load, so a typo fails before anything runs; a value
// still carrying a reference waits for the launch-time pass.
func (u *Usage) Validate(task *runner.Task) error {
	if err := optionalStringParam(task, paramUsageHost, UsageName); err != nil {
		return err
	}

	if err := u.validateHost(task); err != nil {
		return err
	}

	return u.validateLaunchers(task)
}

// Execute implements runner.Runner. The report leaves as a JSON-shaped map,
// which is what lets a downstream action read ${{ action.x.output.summary }}.
// A probe where every login failed still succeeds with its report, because a
// failed action skips the actions that post and alert on it. That gives up the
// engine's retry on such a probe.
func (u *Usage) Execute(ctx context.Context, task *runner.Task) (runner.Result, error) {
	start := time.Now()

	report, err := u.Report(ctx, task)
	if err != nil && !errors.Is(err, errUsageNoLoginAnswered) {
		return runner.Result{}, err
	}

	output, err := report.Map()
	if err != nil {
		return runner.Result{}, &runner.Error{Class: runner.ClassPermanent, Code: codeUsageUnavailable, Message: err.Error(), Cause: err}
	}

	meta := make(map[string]string, len(report.Logins))

	for index := range report.Logins {
		login := &report.Logins[index]
		meta[login.Launcher] = login.summary()
	}

	return runner.Result{
		Output: output,
		Usage:  runner.Usage{Latency: time.Since(start)},
		Meta:   meta,
	}, nil
}

// Report probes every selected launcher in turn. A launcher that fails is
// recorded in its own Error rather than failing the whole probe, so a box where
// only codex is logged in still reports codex, unless the caller ended the
// sweep. When every login failed it returns the report with an error wrapping
// errUsageNoLoginAnswered.
func (u *Usage) Report(ctx context.Context, task *runner.Task) (UsageReport, error) {
	if err := u.Validate(task); err != nil {
		return UsageReport{}, err
	}

	if u.script != nil {
		return u.readReport(ctx, task)
	}

	host, _ := task.Params[paramUsageHost].(string)
	probes := u.probeAll(ctx, task, host, u.selected(task))

	report := UsageReport{Host: host, Logins: make([]UsageLogin, 0, len(probes))}

	for index := range probes {
		report.Logins = append(report.Logins, probes[index].login)
	}

	report.finish(u.resetDue, u.now())

	return report, usageOutcome(ctx, probes)
}

// ClaudeGap reports the wait between two Claude probes and how many of the
// launchers this task selects will pay it, so a caller can say up front that a
// run is waiting on the cache rather than hung.
func (u *Usage) ClaudeGap(task *runner.Task) (time.Duration, int) {
	var claude int

	for _, launcher := range u.selected(task) {
		if launcher.protocol == cfgKeyUsageClaude {
			claude++
		}
	}

	return u.claudeGap, claude
}

// Map renders the report as the JSON object it serializes to, which is the
// shape every other structured built-in returns and the only shape a workflow
// reference can read a field out of.
func (r *UsageReport) Map() (map[string]any, error) {
	encoded, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("encode %s report: %w", UsageName, err)
	}

	var fields map[string]any

	if err := json.Unmarshal(encoded, &fields); err != nil {
		return nil, fmt.Errorf("decode %s report: %w", UsageName, err)
	}

	return fields, nil
}

// String renders one line per login, the compact form a log line or a preview
// cell reads without any table layout.
func (r *UsageReport) String() string {
	lines := make([]string, 0, len(r.Logins)+1)

	if r.Notice != "" {
		lines = append(lines, r.Notice)
	}

	for index := range r.Logins {
		login := &r.Logins[index]
		lines = append(lines, r.prefix()+login.Launcher+": "+login.summary())
	}

	return strings.Join(lines, "\n")
}

// Rows lays the report out header first, one row per window. A login with no
// windows gets a short row whose last cell says why and spans the window columns.
// The score and credit columns appear only when some login carries them, so a
// probe's table keeps its old width.
func (r *UsageReport) Rows() [][]string {
	header := []string{"LOGIN", "PLAN", "WINDOW", "USED", "RESETS"}

	ranked := slices.ContainsFunc(r.Logins, func(login UsageLogin) bool {
		return login.Score != nil || len(login.ResetCredits) > 0
	})
	if ranked {
		header = append(header, "SCORE", "CREDITS")
	}

	rows := make([][]string, 0, len(r.Logins)+1)
	rows = append(rows, header)

	for index := range r.Logins {
		rows = append(rows, r.Logins[index].rows(ranked)...)
	}

	return rows
}

// finish fills the fields derived from the logins, so a probe and a report file
// render the same summary. A notice leads it, where a reader meets it first.
func (r *UsageReport) finish(rule usageResetRule, now time.Time) {
	r.Summary = markdownTable(r.Rows())

	if r.Notice != "" {
		r.Summary = r.Notice + "\n" + r.Summary
	}

	r.HasErrors = slices.ContainsFunc(r.Logins, func(login UsageLogin) bool { return login.Error != "" })
	r.Failures = r.failureLines()
	r.ResetDue = r.resetDueLines(rule, now)
	r.HasResetDue = r.ResetDue != ""
}

// resetDueLines is one line per login that rule calls reset-due, in the shape
// failureLines uses, so one alert template can carry either.
func (r *UsageReport) resetDueLines(rule usageResetRule, now time.Time) string {
	lines := make([]string, 0, len(r.Logins))

	for index := range r.Logins {
		if line, due := r.Logins[index].resetDueLine(rule, now); due {
			lines = append(lines, line)
		}
	}

	return strings.Join(lines, "\n")
}

// resetDueLine describes a login running low on its week with the reset still
// far off while it holds a banked reset. Only a window named 7d counts, since a
// shorter one refills on its own before a banked reset would matter.
func (l *UsageLogin) resetDueLine(rule usageResetRule, now time.Time) (string, bool) {
	if l.Error != "" || len(l.ResetCredits) == 0 {
		return "", false
	}

	index := slices.IndexFunc(l.Windows, func(window UsageWindow) bool { return window.Name == windowSevenDay })
	if index < 0 {
		return "", false
	}

	week := l.Windows[index]
	remaining := usageFullPercent - week.UsedPercent
	untilReset := week.ResetsAt.Sub(now)

	if remaining >= rule.percent || untilReset <= rule.lead {
		return "", false
	}

	firstExpiry := slices.MinFunc(l.ResetCredits, time.Time.Compare)

	return fmt.Sprintf("%s login %s: %s%% of the week left, %s days to the reset, %s, the first expires in %s days",
		l.Protocol, l.Launcher, strconv.FormatFloat(remaining, 'f', 1, 64), usageDays(untilReset),
		bankedResets(len(l.ResetCredits)), usageDays(firstExpiry.Sub(now))), true
}

// usageDays renders a span in days to one decimal, the grain an operator
// deciding whether to spend a reset reads at.
func usageDays(span time.Duration) string {
	return strconv.FormatFloat(span.Hours()/hoursPerDay, 'f', 1, 64)
}

// bankedResets counts the credits with the noun agreeing.
func bankedResets(count int) string {
	if count == 1 {
		return "1 banked reset"
	}

	return strconv.Itoa(count) + " banked resets"
}

// failureLines is one line per failed login, keeping the whole reason.
func (r *UsageReport) failureLines() string {
	lines := make([]string, 0, len(r.Logins))

	for index := range r.Logins {
		if login := &r.Logins[index]; login.Error != "" {
			lines = append(lines, login.Protocol+" login "+login.Launcher+": "+usageOneLine(login.Error))
		}
	}

	return strings.Join(lines, "\n")
}

// usageTerminalCode matches a terminal control sequence, such as the color
// codes a CLI's log lines carry into the stderr tail.
var usageTerminalCode = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)

// usageOneLine strips terminal codes and collapses whitespace. A CLI's error
// can span lines, and a line break inside a table cell or a failures line
// splits it from the login it names.
func usageOneLine(text string) string {
	return strings.Join(strings.Fields(usageTerminalCode.ReplaceAllString(text, "")), " ")
}

// agySignInPrompt is what agy prints, and exits on, when no account is signed
// in. looksReauth knows the Codex and Claude Code sign-in failures but not it.
const agySignInPrompt = "please sign in"

// usageSignInCell is the whole table cell for a login that could not sign in,
// where the operator's next step is to sign it in again.
const usageSignInCell = "authentication error"

// usageSignInFailed reports whether a failure is a login that could not sign
// in, from the same markers a CLI run reads as needing re-authentication.
func usageSignInFailed(reason string) bool {
	lowered := strings.ToLower(reason)

	return looksReauth(lowered) || strings.Contains(lowered, agySignInPrompt)
}

// prefix names the host on every line rather than on a header of its own, so a
// truncated preview still says which machine the numbers came from.
func (r *UsageReport) prefix() string {
	if r.Host == "" {
		return ""
	}

	return r.Host + "/"
}

// summary is the one-line form that lands in Meta, in String, and in a failed
// login's table row. A failed probe reports why there instead of an empty
// window list, and a login that could not sign in says only that.
func (l *UsageLogin) summary() string {
	if l.Error != "" {
		reason := usageOneLine(l.Error)
		if usageSignInFailed(reason) {
			return usageSignInCell
		}

		return "error: " + reason
	}

	if len(l.Windows) == 0 {
		return "no windows"
	}

	parts := make([]string, 0, len(l.Windows))

	for _, window := range l.Windows {
		parts = append(parts, window.Name+" "+strconv.FormatFloat(window.UsedPercent, 'f', percentPrecision, 64)+"%")
	}

	return strings.Join(parts, " ")
}

// rows names the launcher, plan, score and credits on the first window only, so
// one login reads as one block. The base name drops an install path that would
// only widen the column.
func (l *UsageLogin) rows(ranked bool) [][]string {
	name := path.Base(l.Launcher)

	if len(l.Windows) == 0 {
		return [][]string{{name, l.Plan, l.summary()}}
	}

	rows := make([][]string, 0, len(l.Windows))
	plan := l.Plan
	rank := l.rankCells()

	for _, window := range l.Windows {
		row := []string{
			name, plan, window.Name, strconv.FormatFloat(window.UsedPercent, 'f', percentPrecision, 64) + "%",
			usageResetCell(window.ResetsAt),
		}

		if ranked {
			row = append(row, rank...)
		}

		rows = append(rows, row)
		name, plan, rank = "", "", []string{"", ""}
	}

	return rows
}

// usageResetCell leaves the cell blank for a window with no reset time, which
// agy reports for a bucket nothing has been spent from.
func usageResetCell(resetsAt time.Time) string {
	if resetsAt.IsZero() {
		return ""
	}

	return resetsAt.UTC().Format(usageResetLayout)
}

// rankCells shows the credits as a count because their expiry times ride in
// the JSON. A login the script left unscored shows a dash rather than a
// misleading zero.
func (l *UsageLogin) rankCells() []string {
	score := "-"
	if l.Score != nil {
		score = strconv.FormatFloat(*l.Score, 'f', 1, 64)
	}

	return []string{score, strconv.Itoa(len(l.ResetCredits))}
}

// markdownTable renders rows as a padded pipe table inside a code fence, because
// chat clients draw a bare pipe table in proportional type or drop it.
func markdownTable(rows [][]string) string {
	widths := columnWidths(rows)

	var table strings.Builder

	table.WriteString("```\n")

	for index, row := range rows {
		writeMarkdownRow(&table, row, widths)

		if index == 0 {
			writeMarkdownRule(&table, widths)
		}
	}

	table.WriteString("```")

	return table.String()
}

// columnWidths measures every cell but a short row's last, which spans the rest of
// the line the way tabwriter treats an unterminated cell.
func columnWidths(rows [][]string) []int {
	widths := make([]int, len(rows[0]))

	for _, row := range rows {
		measured := row
		if len(row) < len(widths) {
			measured = row[:len(row)-1]
		}

		for index, cell := range measured {
			widths[index] = max(widths[index], len(cell))
		}
	}

	return widths
}

// writeMarkdownRow pads each cell to its column. A short row's last cell is
// written as is, since it spans the columns it does not fill.
func writeMarkdownRow(table *strings.Builder, row []string, widths []int) {
	table.Grow(markdownRowWidth(widths))
	table.WriteString("|")

	for index, cell := range row {
		var pad int

		if len(row) == len(widths) || index < len(row)-1 {
			pad = widths[index] - len(cell)
		}

		table.WriteByte(' ')
		table.WriteString(cell)
		table.WriteString(strings.Repeat(" ", pad))
		table.WriteString(" |")
	}

	table.WriteString("\n")
}

// markdownCellPadding is the space on either side of a cell, which the rule under
// the header has to span too.
const markdownCellPadding = 2

// markdownRowWidth is the byte length of one padded row or rule, so each write
// grows the builder once instead of per cell.
func markdownRowWidth(widths []int) int {
	total := len("|\n")
	for _, width := range widths {
		total += width + markdownCellPadding + len("|")
	}

	return total
}

// writeMarkdownRule writes the header separator a Markdown table requires.
func writeMarkdownRule(table *strings.Builder, widths []int) {
	table.Grow(markdownRowWidth(widths))
	table.WriteString("|")

	for _, width := range widths {
		table.WriteString(strings.Repeat("-", width+markdownCellPadding))
		table.WriteByte('|')
	}

	table.WriteString("\n")
}

// percentPrecision prints a whole percent without a trailing ".0" and keeps a
// fractional one intact, since the CLIs report both shapes.
const percentPrecision = -1

// validateHost checks the optional host param against the configured table. An
// empty value reads as "run here", which is what an unset workflow input
// resolves to.
func (u *Usage) validateHost(task *runner.Task) error {
	name, _ := task.Params[paramUsageHost].(string)
	if name == "" {
		return nil
	}

	if !task.Resolved && strings.Contains(name, refOpen) {
		return nil
	}

	if u.script != nil && name != u.script.host {
		return &runner.Error{
			Class: runner.ClassPermanent, Code: codeUsageUnknownHost,
			Message: fmt.Sprintf("[runner.%s] reads its report from %s, so it has none for host %s", UsageName, u.script.where(), name),
		}
	}

	host, known := u.hosts[name]
	if !known {
		return &runner.Error{
			Class: runner.ClassPermanent, Code: codeUsageUnknownHost,
			Message: fmt.Sprintf("no [host.%s] block is configured", name),
		}
	}

	if host.SSH == "" {
		return &runner.Error{
			Class: runner.ClassPermanent, Code: codeUsageHostNoSSH,
			Message: fmt.Sprintf("host %s has no ssh alias, so %s cannot reach it", name, UsageName),
		}
	}

	return nil
}

// validateLaunchers checks the optional narrowing list. Every entry has to name
// a configured launcher, because a typo that silently probed nothing would look
// exactly like a host with no logins.
func (u *Usage) validateLaunchers(task *runner.Task) error {
	raw, exists := task.Params[paramUsageLaunchers]
	if !exists {
		return nil
	}

	if deferred, isText := raw.(string); isText && !task.Resolved && strings.Contains(deferred, refOpen) {
		return nil
	}

	items, isList := raw.([]any)
	if !isList {
		return &runner.Error{
			Class: runner.ClassPermanent, Code: codeUsageBadLaunchers,
			Message: paramUsageLaunchers + " must be a list of strings",
		}
	}

	// An empty list narrows the run to nothing, which reads at a glance like
	// "probe them all". Refusing it at load beats a run that quietly did none.
	if len(items) == 0 {
		return &runner.Error{
			Class: runner.ClassPermanent, Code: codeUsageBadLaunchers,
			Message: paramUsageLaunchers + " must name at least one configured launcher",
		}
	}

	for index, item := range items {
		name, isString := item.(string)
		if !isString {
			return &runner.Error{
				Class: runner.ClassPermanent, Code: codeUsageBadLaunchers,
				Message: fmt.Sprintf("%s[%d] must be a string, got %T", paramUsageLaunchers, index, item),
			}
		}

		if err := u.checkKnownLauncher(task, name); err != nil {
			return err
		}
	}

	return nil
}

// checkKnownLauncher refuses one name the config never listed, deferring while
// it still carries a reference. A script's report names its own launchers, so
// in that mode the name is checked against the file when it is read.
func (u *Usage) checkKnownLauncher(task *runner.Task, name string) error {
	if u.script != nil || (!task.Resolved && strings.Contains(name, refOpen)) {
		return nil
	}

	if slices.ContainsFunc(u.launchers, func(l usageLauncher) bool { return l.name == name }) {
		return nil
	}

	return &runner.Error{
		Class: runner.ClassPermanent, Code: codeUsageUnknownLauncher,
		Message: fmt.Sprintf("launcher %s is not listed in [runner.%s]", name, UsageName),
	}
}

// selected narrows the configured launchers to the ones the task asked for,
// keeping config order so two runs report in the same sequence.
func (u *Usage) selected(task *runner.Task) []usageLauncher {
	items, isList := task.Params[paramUsageLaunchers].([]any)
	if !isList {
		return u.launchers
	}

	wanted := make(map[string]struct{}, len(items))

	for _, item := range items {
		if name, isString := item.(string); isString {
			wanted[name] = struct{}{}
		}
	}

	chosen := make([]usageLauncher, 0, len(wanted))

	for _, launcher := range u.launchers {
		if _, ok := wanted[launcher.name]; ok {
			chosen = append(chosen, launcher)
		}
	}

	return chosen
}

// usageProbe is one launcher's outcome.
type usageProbe struct {
	// err is the failure behind login.Error, kept so the sweep failure can carry
	// it as a cause a reader matches with errors.Is.
	err   error
	login UsageLogin
}

// probeAll runs the selected launchers in order, spacing consecutive Claude
// probes apart. They stay sequential on purpose: Claude Code caches its
// get_usage answer in the shared config directory for about a minute and does
// not key it by login, so two probes running together would report one login's
// numbers twice.
func (u *Usage) probeAll(
	ctx context.Context, task *runner.Task, host string, selected []usageLauncher,
) []usageProbe {
	probes := make([]usageProbe, 0, len(selected))

	var claudeProbed bool

	for index, launcher := range selected {
		if launcher.protocol == cfgKeyUsageClaude {
			if claudeProbed && !u.waitClaudeGap(ctx, task) {
				return append(probes, unprobed(selected[index:])...)
			}

			claudeProbed = true
		}

		probes = append(probes, u.probe(ctx, task, host, launcher))
	}

	return probes
}

// waitClaudeGap spaces two Claude probes apart, honoring the task deadline as
// well as ctx. A wait cut short answers false, which leaves the launchers still
// to come unprobed rather than reporting the previous login's cached numbers.
func (u *Usage) waitClaudeGap(ctx context.Context, task *runner.Task) bool {
	if u.claudeGap <= 0 {
		return true
	}

	waitCtx := ctx

	if !task.Deadline.IsZero() {
		var cancel context.CancelFunc

		waitCtx, cancel = context.WithDeadline(ctx, task.Deadline)
		defer cancel()
	}

	return u.sleep(waitCtx, u.claudeGap)
}

// unprobed records the launchers a cut-short wait never reached, so the report
// says they were skipped instead of leaving them out of it.
func unprobed(launchers []usageLauncher) []usageProbe {
	probes := make([]usageProbe, 0, len(launchers))

	for _, launcher := range launchers {
		probes = append(probes, usageProbe{err: errUsageUnprobed, login: UsageLogin{
			Launcher: launcher.name,
			Protocol: launcher.protocol,
			Error:    errUsageUnprobed.Error(),
		}})
	}

	return probes
}

// probe runs one launcher under its own deadline and turns the exchange into a
// report entry.
func (u *Usage) probe(ctx context.Context, task *runner.Task, host string, launcher usageLauncher) usageProbe {
	login := UsageLogin{Launcher: launcher.name, Protocol: launcher.protocol}

	dialog, err := usageDialogFor(launcher.protocol, u.version)
	if err != nil {
		login.Error = err.Error()

		return usageProbe{err: err, login: login}
	}

	runCtx, cancel := u.runContext(ctx, task)
	defer cancel()

	detail, err := u.converse(runCtx, cancel, host, launcher.name, dialog)
	if err != nil {
		login.Error = err.Error()

		return usageProbe{err: err, login: login}
	}

	login.Plan = detail.plan
	login.Windows = detail.windows
	login.ResetCredits = unexpiredCredits(detail.resetCredits, u.now())

	return usageProbe{login: login}
}

// runContext derives the effective deadline: the config timeout as the
// backstop, Task.Deadline when the engine set an earlier one. Only the config
// timeout ends the context with errConfigTimeout as its cause, so a probe can
// tell its own limit from the caller's deadline.
func (u *Usage) runContext(ctx context.Context, task *runner.Task) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(u.timeout)

	if !task.Deadline.IsZero() && task.Deadline.Before(deadline) {
		return context.WithDeadline(ctx, task.Deadline)
	}

	return context.WithDeadlineCause(ctx, deadline, errConfigTimeout)
}

// usageOutcome decides the action's own result. If the caller's context ended
// while a probe failed or was skipped, the error is unclassified and wraps the
// context's error. Otherwise one live login is a success, and only a clean
// sweep of failures is an error, with each probe's error as its cause.
func usageOutcome(ctx context.Context, probes []usageProbe) error {
	if len(probes) == 0 {
		return &runner.Error{
			Class: runner.ClassPermanent, Code: codeUsageUnavailable,
			Message: "no launchers are configured for " + UsageName,
		}
	}

	reasons := make([]string, 0, len(probes))
	causes := make([]error, 0, len(probes))

	var answered bool

	for index := range probes {
		probe := &probes[index]
		if probe.login.Error == "" {
			answered = true

			continue
		}

		reasons = append(reasons, probe.login.Launcher+": "+probe.login.Error)
		causes = append(causes, probe.err)
	}

	switch {
	case len(reasons) == 0:
		return nil
	case ctx.Err() != nil:
		return fmt.Errorf("probe usage: %s: %w", strings.Join(reasons, "; "), ctx.Err())
	case answered:
		return nil
	}

	// Execute never returns this error, so no engine reads its class. Permanent
	// is what the engine assumes for an error that carries none.
	return &runner.Error{
		Class: runner.ClassPermanent, Code: codeUsageUnavailable,
		Message: errUsageNoLoginAnswered.Error() + ": " + strings.Join(reasons, "; "),
		Cause:   errors.Join(append(causes, errUsageNoLoginAnswered)...),
	}
}

// unexpiredCredits keeps the credits that expire after now, the same cut the
// report file's credits get, so both modes count a banked reset alike.
func unexpiredCredits(expiries []time.Time, now time.Time) []time.Time {
	return slices.DeleteFunc(expiries, func(expiry time.Time) bool { return !expiry.After(now) })
}

// decodeUsageTimeout reads the wall-clock bound on one launcher probe or one
// script run, in seconds. A probe that never returns would hold the action open past its
// schedule, so the bound applies whether or not the operator wrote one.
func decodeUsageTimeout(cfg map[string]any, fallback time.Duration) (time.Duration, error) {
	seconds, present, err := configInt(cfg, cfgKeyTimeout)
	if err != nil {
		return 0, err
	}

	if !present {
		return fallback, nil
	}

	if seconds <= 0 {
		return 0, fmt.Errorf("%w: %s must be a positive number of seconds", ErrConfigValue, cfgKeyTimeout)
	}

	return time.Duration(seconds) * time.Second, nil
}

// decodeUsageClaudeGap reads the spacing between two Claude probes. Zero is
// allowed and means no wait, which is right for an operator whose launchers
// give each login a config directory of its own.
func decodeUsageClaudeGap(cfg map[string]any) (time.Duration, error) {
	seconds, present, err := configInt(cfg, cfgKeyUsageClaudeGap)
	if err != nil {
		return 0, err
	}

	if !present {
		return defaultUsageClaudeGap, nil
	}

	if seconds < 0 {
		return 0, fmt.Errorf("%w: %s must not be negative", ErrConfigValue, cfgKeyUsageClaudeGap)
	}

	return time.Duration(seconds) * time.Second, nil
}

// decodeUsageResetRule reads the two reset-due thresholds. Both modes take
// them, since a report file and a probe both carry the windows and credits the
// rule reads.
func decodeUsageResetRule(cfg map[string]any) (usageResetRule, error) {
	percent, present, err := configFloat(cfg, cfgKeyUsageResetDuePercent)
	if err != nil {
		return usageResetRule{}, err
	}

	if !present {
		percent = defaultUsageResetDuePercent
	}

	// The negated range test also refuses NaN, which TOML can spell and which
	// would otherwise make every comparison false and the rule never fire.
	if !(percent >= 0 && percent <= usageFullPercent) {
		return usageResetRule{}, fmt.Errorf("%w: %s must be within 0 to 100", ErrConfigValue, cfgKeyUsageResetDuePercent)
	}

	lead, err := decodeUsageResetDueLead(cfg)
	if err != nil {
		return usageResetRule{}, err
	}

	return usageResetRule{lead: lead, percent: percent}, nil
}

// decodeUsageResetDueLead reads how long before the weekly reset a login stops
// counting as reset-due. It is a duration string rather than seconds because
// the useful values run to days.
func decodeUsageResetDueLead(cfg map[string]any) (time.Duration, error) {
	text, err := configValue(cfg, cfgKeyUsageResetDueLead, defaultUsageResetDueLead)
	if err != nil {
		return 0, err
	}

	lead, err := time.ParseDuration(text)
	if err != nil || lead <= 0 {
		return 0, fmt.Errorf("%w: %s must be a positive duration such as %q", ErrConfigValue,
			cfgKeyUsageResetDueLead, defaultUsageResetDueLead)
	}

	return lead, nil
}

// decodeUsageLaunchers reads every launcher list into one ordered set. A name
// listed under two protocols is refused: the report keys Meta by launcher, so
// the second entry would overwrite the first. agy has no default launcher, so
// a host that never lists one gets no agy row rather than a failed one.
func decodeUsageLaunchers(cfg map[string]any) ([]usageLauncher, error) {
	lists := []struct{ key, fallback string }{
		{cfgKeyUsageClaude, defaultClaudeCommand},
		{cfgKeyUsageCodex, defaultCodexCommand},
		{cfgKeyUsageAgy, ""},
	}

	var launchers []usageLauncher

	for _, list := range lists {
		entries, err := usageLauncherList(cfg, list.key, list.fallback)
		if err != nil {
			return nil, err
		}

		launchers = append(launchers, entries...)
	}

	protocols := make(map[string]string, len(launchers))

	for _, entry := range launchers {
		if other, taken := protocols[entry.name]; taken {
			return nil, fmt.Errorf("%w: launcher %q is listed under both %s and %s",
				ErrConfigValue, entry.name, other, entry.protocol)
		}

		protocols[entry.name] = entry.protocol
	}

	return launchers, nil
}

// usageLauncherList decodes one protocol's list. An absent key takes the
// default launcher when the protocol has one; a key written as an empty array
// means the operator has no login of that kind, which is a different thing and
// stays empty.
func usageLauncherList(cfg map[string]any, key, fallback string) ([]usageLauncher, error) {
	names, err := configStrings(cfg, key)
	if err != nil {
		return nil, err
	}

	if names == nil && fallback != "" {
		names = []string{fallback}
	}

	launchers := make([]usageLauncher, 0, len(names))

	for _, name := range names {
		if err := checkUsageLauncher(key, name); err != nil {
			return nil, err
		}

		launchers = append(launchers, usageLauncher{name: name, protocol: key})
	}

	return launchers, nil
}

// checkUsageLauncher holds one entry to a bare name or a resolvable path. A
// relative path is refused because it would resolve against whatever working
// directory the probe happened to have, which config cannot promise.
func checkUsageLauncher(key, name string) error {
	if !usageLauncherPattern.MatchString(name) {
		return fmt.Errorf("%w: %s entry %q must match %s", ErrConfigValue, key, name, usageLauncherPattern)
	}

	if strings.HasSuffix(name, "/") {
		return fmt.Errorf("%w: %s entry %q must not end with a slash", ErrConfigValue, key, name)
	}

	if !strings.Contains(name, "/") {
		return nil
	}

	if !strings.HasPrefix(name, "/") && !strings.HasPrefix(name, usageHomePrefix) {
		return fmt.Errorf("%w: %s entry %q must be a bare name, an absolute path, or start with %q",
			ErrConfigValue, key, name, usageHomePrefix)
	}

	return nil
}

// usageSSHCommand picks the program that opens the remote hop. An empty name
// is the ordinary case: only a caller substituting its own program passes one.
func usageSSHCommand(configured string) string {
	if configured == "" {
		return "ssh"
	}

	return configured
}

// usageSleeper falls back to a real wait. Naming one is a caller's way of
// keeping the gap off the clock.
func usageSleeper(configured UsageSleeper) UsageSleeper {
	if configured != nil {
		return configured
	}

	return func(ctx context.Context, gap time.Duration) bool {
		timer := time.NewTimer(gap)
		defer timer.Stop()

		select {
		case <-timer.C:
			return true
		case <-ctx.Done():
			return false
		}
	}
}

// usageVersion falls back to a placeholder the Codex handshake accepts, for the
// callers that have no build version to report.
func usageVersion(configured string) string {
	if configured == "" {
		return "0.0.0"
	}

	return configured
}

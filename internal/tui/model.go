package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/tohku/skrun/internal/audit"
	"github.com/tohku/skrun/internal/registry"
	"github.com/tohku/skrun/internal/runtime"
	"github.com/tohku/skrun/internal/secret"
	"github.com/tohku/skrun/internal/spec"
)

// Tab identifies one of the four primary views defined in ADR-0013.
type Tab int

const (
	TabSkills Tab = iota
	TabAudit
	TabSecrets
	TabRuntime
)

var tabNames = []string{"1:Skills", "2:Audit", "3:Secrets", "4:Runtime"}

var auditStatusFilters = []string{"", audit.StatusBlocked, audit.StatusError, audit.StatusOK}

type modalMode int

const (
	modalNone modalMode = iota
	modalWorkflowPreview
	modalConfirmUninstall
	modalConfirmDeleteSecret
	modalSelectGrantSkill
	modalSelectRevokeSkill
)

// Async Bubble Tea messages.
type skillsLoadedMsg struct {
	items []*registry.InstalledSkill
	err   error
}

type auditLoadedMsg struct {
	items []audit.Record
	err   error
}

type secretsLoadedMsg struct {
	items []secret.EntryMeta
	err   error
}

type runtimeLoadedMsg struct {
	healthy    bool
	healthErr  error
	engineInfo *runtime.EngineInfo
	containers []runtime.ManagedContainer
	listErr    error
}

type actionResultMsg struct {
	message string
	err     error
	reload  Tab
}

// Model implements the Bubble Tea Elm state machine for `skrun ui`.
type Model struct {
	cfg    Config
	styles themeStyles

	width  int
	height int

	activeTab Tab
	modal     modalMode

	// Skills tab state
	skills         []*registry.InstalledSkill
	skillsErr      error
	skillCursor    int
	workflowScroll int

	// Audit tab state
	auditRecords  []audit.Record
	auditErr      error
	auditCursor   int
	auditFilterIx int
	auditExpanded bool

	// Secrets tab state
	secrets         []secret.EntryMeta
	secretsErr      error
	secretCursor    int
	pickChoices     []string
	pickCursor      int
	pendingKey      string
	pendingScope    string
	pendingSkill    string

	// Runtime tab state
	runtimeHealthy bool
	runtimeErr     error
	engineInfo     *runtime.EngineInfo
	containers     []runtime.ManagedContainer
	runtimeCursor  int

	// Status banner feedback
	statusText  string
	statusIsErr bool
}

// NewModel constructs an initialized Model ready for Bubble Tea or direct unit tests.
func NewModel(cfg Config) Model {
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = "0.3.0"
	}
	return Model{
		cfg:    cfg,
		styles: defaultStyles(),
		width:  100,
		height: 28,
	}
}

// Init kicks off initial async data loading across all four views.
func (m Model) Init() tea.Cmd {
	return tea.Batch(
		m.loadSkillsCmd(),
		m.loadAuditCmd(),
		m.loadSecretsCmd(),
		m.loadRuntimeCmd(),
	)
}

// Update handles keyboard input, terminal resizing, and async refresh messages.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		if msg.Width > 0 {
			m.width = msg.Width
		}
		if msg.Height > 0 {
			m.height = msg.Height
		}
		return m, nil

	case skillsLoadedMsg:
		m.skills = msg.items
		m.skillsErr = msg.err
		m.skillCursor = clampCursor(m.skillCursor, len(m.skills))
		return m, nil

	case auditLoadedMsg:
		m.auditRecords = msg.items
		m.auditErr = msg.err
		m.auditCursor = clampCursor(m.auditCursor, len(m.auditRecords))
		return m, nil

	case secretsLoadedMsg:
		m.secrets = msg.items
		m.secretsErr = msg.err
		m.secretCursor = clampCursor(m.secretCursor, len(m.secrets))
		return m, nil

	case runtimeLoadedMsg:
		m.runtimeHealthy = msg.healthy
		if msg.healthErr != nil {
			m.runtimeErr = msg.healthErr
		} else {
			m.runtimeErr = msg.listErr
		}
		m.engineInfo = msg.engineInfo
		m.containers = msg.containers
		m.runtimeCursor = clampCursor(m.runtimeCursor, len(m.containers))
		return m, nil

	case actionResultMsg:
		if msg.err != nil {
			m.statusText = msg.err.Error()
			m.statusIsErr = true
		} else {
			m.statusText = msg.message
			m.statusIsErr = false
		}
		switch msg.reload {
		case TabSkills:
			return m, m.loadSkillsCmd()
		case TabAudit:
			return m, m.loadAuditCmd()
		case TabSecrets:
			return m, m.loadSecretsCmd()
		case TabRuntime:
			return m, m.loadRuntimeCmd()
		default:
			return m, nil
		}

	case tea.KeyMsg:
		return m.handleKey(msg)
	}

	return m, nil
}

func (m Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	if key == "ctrl+c" {
		return m, tea.Quit
	}

	// Route modal dialogs first.
	switch m.modal {
	case modalWorkflowPreview:
		switch key {
		case "esc", "q", "enter", "v":
			m.modal = modalNone
			m.workflowScroll = 0
		case "j", "down":
			m.workflowScroll++
		case "k", "up":
			if m.workflowScroll > 0 {
				m.workflowScroll--
			}
		case "pgdown":
			m.workflowScroll += 10
		case "pgup":
			m.workflowScroll -= 10
			if m.workflowScroll < 0 {
				m.workflowScroll = 0
			}
		}
		return m, nil

	case modalConfirmUninstall:
		switch key {
		case "y", "Y":
			name := m.pendingSkill
			m.modal = modalNone
			m.pendingSkill = ""
			return m, m.uninstallSkillCmd(name)
		case "n", "N", "esc", "q":
			m.modal = modalNone
			m.pendingSkill = ""
			m.statusText = "Uninstall cancelled."
			m.statusIsErr = false
		}
		return m, nil

	case modalConfirmDeleteSecret:
		switch key {
		case "y", "Y":
			sk, sc := m.pendingKey, m.pendingScope
			m.modal = modalNone
			m.pendingKey, m.pendingScope = "", ""
			return m, m.deleteSecretCmd(sk, sc)
		case "n", "N", "esc", "q":
			m.modal = modalNone
			m.pendingKey, m.pendingScope = "", ""
			m.statusText = "Secret deletion cancelled."
			m.statusIsErr = false
		}
		return m, nil

	case modalSelectGrantSkill, modalSelectRevokeSkill:
		switch key {
		case "esc", "q":
			m.modal = modalNone
			m.pickChoices = nil
			m.pickCursor = 0
		case "j", "down":
			if m.pickCursor < len(m.pickChoices)-1 {
				m.pickCursor++
			}
		case "k", "up":
			if m.pickCursor > 0 {
				m.pickCursor--
			}
		case "enter":
			if m.pickCursor >= 0 && m.pickCursor < len(m.pickChoices) {
				chosenSkill := m.pickChoices[m.pickCursor]
				secretKey := m.pendingKey
				isGrant := m.modal == modalSelectGrantSkill
				m.modal = modalNone
				m.pickChoices = nil
				m.pickCursor = 0
				m.pendingKey = ""
				if isGrant {
					return m, m.grantSecretCmd(chosenSkill, secretKey)
				}
				return m, m.revokeSecretCmd(chosenSkill, secretKey)
			}
		}
		return m, nil
	}

	// Global navigation shortcuts.
	switch key {
	case "q":
		return m, tea.Quit
	case "1":
		m.activeTab = TabSkills
		return m, m.loadSkillsCmd()
	case "2":
		m.activeTab = TabAudit
		return m, m.loadAuditCmd()
	case "3":
		m.activeTab = TabSecrets
		return m, tea.Batch(m.loadSecretsCmd(), m.loadSkillsCmd())
	case "4":
		m.activeTab = TabRuntime
		return m, m.loadRuntimeCmd()
	case "tab":
		m.activeTab = (m.activeTab + 1) % Tab(len(tabNames))
		return m, m.reloadCurrentTabCmd()
	case "shift+tab":
		m.activeTab = (m.activeTab + Tab(len(tabNames)) - 1) % Tab(len(tabNames))
		return m, m.reloadCurrentTabCmd()
	case "r":
		m.statusText = "Refreshed."
		m.statusIsErr = false
		return m, m.reloadCurrentTabCmd()
	}

	// Per-tab navigation & actions.
	switch m.activeTab {
	case TabSkills:
		switch key {
		case "j", "down":
			m.skillCursor = clampCursor(m.skillCursor+1, len(m.skills))
		case "k", "up":
			m.skillCursor = clampCursor(m.skillCursor-1, len(m.skills))
		case "enter", "v":
			if len(m.skills) > 0 {
				m.modal = modalWorkflowPreview
				m.workflowScroll = 0
			}
		case "d":
			if len(m.skills) > 0 {
				m.pendingSkill = m.skills[m.skillCursor].Package.Spec.Name
				m.modal = modalConfirmUninstall
			}
		}

	case TabAudit:
		switch key {
		case "j", "down":
			m.auditCursor = clampCursor(m.auditCursor+1, len(m.auditRecords))
		case "k", "up":
			m.auditCursor = clampCursor(m.auditCursor-1, len(m.auditRecords))
		case "enter":
			if len(m.auditRecords) > 0 {
				m.auditExpanded = !m.auditExpanded
			}
		case "f":
			m.auditFilterIx = (m.auditFilterIx + 1) % len(auditStatusFilters)
			m.auditCursor = 0
			return m, m.loadAuditCmd()
		}

	case TabSecrets:
		switch key {
		case "j", "down":
			m.secretCursor = clampCursor(m.secretCursor+1, len(m.secrets))
		case "k", "up":
			m.secretCursor = clampCursor(m.secretCursor-1, len(m.secrets))
		case "g":
			if len(m.secrets) == 0 {
				return m, nil
			}
			entry := m.secrets[m.secretCursor]
			if entry.Scope != secret.ScopeGlobal {
				m.statusText = fmt.Sprintf("Secret %q is already skill-scoped (%s).", entry.Key, entry.Scope)
				m.statusIsErr = false
				return m, nil
			}
			choices := m.installedSkillNames()
			if len(choices) == 0 {
				m.statusText = "No installed skills available to grant."
				m.statusIsErr = true
				return m, nil
			}
			m.pendingKey = entry.Key
			m.pickChoices = choices
			m.pickCursor = 0
			m.modal = modalSelectGrantSkill
		case "x":
			if len(m.secrets) == 0 {
				return m, nil
			}
			entry := m.secrets[m.secretCursor]
			if entry.Scope != secret.ScopeGlobal || len(entry.GrantedSkills) == 0 {
				m.statusText = fmt.Sprintf("Secret %q has no global grants to revoke.", entry.Key)
				m.statusIsErr = false
				return m, nil
			}
			m.pendingKey = entry.Key
			m.pickChoices = append([]string(nil), entry.GrantedSkills...)
			m.pickCursor = 0
			m.modal = modalSelectRevokeSkill
		case "d":
			if len(m.secrets) > 0 {
				entry := m.secrets[m.secretCursor]
				m.pendingKey = entry.Key
				m.pendingScope = entry.Scope
				m.modal = modalConfirmDeleteSecret
			}
		}

	case TabRuntime:
		switch key {
		case "j", "down":
			m.runtimeCursor = clampCursor(m.runtimeCursor+1, len(m.containers))
		case "k", "up":
			m.runtimeCursor = clampCursor(m.runtimeCursor-1, len(m.containers))
		case "p":
			return m, m.purgeZombiesCmd()
		}
	}

	return m, nil
}

// View renders the active tab, optional modal overlay, status banner, and keybinding bar.
func (m Model) View() string {
	var b strings.Builder

	// Header with brand & tabs.
	var tabs []string
	tabs = append(tabs, m.styles.brand.Render("skrun v"+m.cfg.Version))
	for i, name := range tabNames {
		if Tab(i) == m.activeTab {
			tabs = append(tabs, m.styles.tabActive.Render(name))
		} else {
			tabs = append(tabs, m.styles.tabInactive.Render(name))
		}
	}
	b.WriteString(m.styles.headerBar.Width(maxInt(m.width, 40)).Render(strings.Join(tabs, "")))
	b.WriteString("\n")

	// Body (either modal overlay or active tab).
	switch m.modal {
	case modalWorkflowPreview:
		b.WriteString(m.renderWorkflowModal())
	case modalConfirmUninstall:
		b.WriteString(m.renderConfirmBox(
			"Confirm Uninstall",
			fmt.Sprintf("Uninstall skill %q and remove its skrun-managed SKILL.md?", m.pendingSkill),
			"[y] confirm   [n/Esc] cancel",
		))
	case modalConfirmDeleteSecret:
		b.WriteString(m.renderConfirmBox(
			"Confirm Secret Deletion",
			fmt.Sprintf("Delete encrypted secret %q (scope: %s)?", m.pendingKey, m.pendingScope),
			"[y] confirm   [n/Esc] cancel",
		))
	case modalSelectGrantSkill:
		b.WriteString(m.renderSkillPickerModal("Grant Secret "+m.pendingKey+" to Skill"))
	case modalSelectRevokeSkill:
		b.WriteString(m.renderSkillPickerModal("Revoke Secret "+m.pendingKey+" from Skill"))
	default:
		switch m.activeTab {
		case TabSkills:
			b.WriteString(m.renderSkillsView())
		case TabAudit:
			b.WriteString(m.renderAuditView())
		case TabSecrets:
			b.WriteString(m.renderSecretsView())
		case TabRuntime:
			b.WriteString(m.renderRuntimeView())
		}
	}

	if m.statusText != "" {
		b.WriteString("\n")
		if m.statusIsErr {
			b.WriteString(m.styles.bannerError.Render("Error: " + m.statusText))
		} else {
			b.WriteString(m.styles.bannerInfo.Render("Info: " + m.statusText))
		}
	}

	b.WriteString("\n")
	b.WriteString(m.styles.footer.Render(m.footerHints()))
	return b.String()
}

func (m Model) renderSkillsView() string {
	var b strings.Builder
	if m.skillsErr != nil {
		return m.styles.bannerError.Render(fmt.Sprintf("Failed to load installed skills: %v", m.skillsErr))
	}
	if len(m.skills) == 0 {
		return m.styles.muted.Render("No skills installed. Run `skrun install ./examples/media-kit` to add one.")
	}

	b.WriteString(m.styles.tableHeader.Render(fmt.Sprintf("  %-18s %-8s %-10s %-10s %s",
		"NAME", "VERSION", "NETWORK", "WORKSPACE", "ENTRYPOINTS")))
	b.WriteString("\n")

	for i, item := range m.skills {
		s := item.Package.Spec
		ver := s.Version
		if ver == "" {
			ver = "-"
		}
		epCol := strings.Join(s.Entrypoints, ", ")
		prefix := "  "
		if i == m.skillCursor {
			prefix = "> "
		}
		line := fmt.Sprintf("%s%-18s %-8s %-10s %-10s %s",
			prefix,
			truncateRunes(s.Name, 18),
			truncateRunes(ver, 8),
			truncateRunes(string(s.Permissions.Network), 10),
			truncateRunes(string(s.Permissions.Workspace), 10),
			epCol,
		)
		line = truncateRunes(line, maxInt(m.width-2, 40))
		if i == m.skillCursor {
			b.WriteString(m.styles.rowSelected.Render(line))
		} else {
			b.WriteString(m.styles.rowNormal.Render(line))
		}
		b.WriteString("\n")
	}

	sel := m.skills[m.skillCursor]
	s := sel.Package.Spec
	var detail strings.Builder
	detail.WriteString(m.styles.detailTitle.Render("Skill Details: "+s.Name) + "\n")
	detail.WriteString(fmt.Sprintf("Image:       %s\n", s.Image))
	detail.WriteString(fmt.Sprintf("Entrypoints: %s\n", strings.Join(s.Entrypoints, ", ")))
	if s.Description != "" {
		detail.WriteString(fmt.Sprintf("Description: %s\n", truncateRunes(s.Description, maxInt(m.width-18, 30))))
	}
	resLine := fmt.Sprintf("%d MB RAM, %.2g CPUs", s.Permissions.MemoryMB, s.Permissions.CPUs)
	if s.Permissions.TmpfsMB > 0 && s.Permissions.TmpfsMB != spec.DefaultTmpfsMB {
		resLine += fmt.Sprintf(", %d MB /tmp", s.Permissions.TmpfsMB)
	}
	if s.Permissions.ShmMB > 0 && s.Permissions.ShmMB != spec.DefaultShmMB {
		resLine += fmt.Sprintf(", %d MB /dev/shm", s.Permissions.ShmMB)
	}
	if s.Permissions.PidsLimit > 0 && s.Permissions.PidsLimit != spec.DefaultPidsLimit {
		resLine += fmt.Sprintf(", %d PIDs", s.Permissions.PidsLimit)
	}
	if s.Permissions.TimeoutSec > 0 && s.Permissions.TimeoutSec != spec.DefaultTimeoutSec {
		resLine += fmt.Sprintf(", %ds timeout", s.Permissions.TimeoutSec)
	}
	detail.WriteString(fmt.Sprintf("Resources:   %s\n", resLine))
	if len(s.Permissions.AllowedDomains) > 0 {
		detail.WriteString(fmt.Sprintf("Domains:     %s\n", strings.Join(s.Permissions.AllowedDomains, ", ")))
	}
	if len(s.Permissions.Secrets) > 0 {
		detail.WriteString(fmt.Sprintf("Secrets:     %s\n", strings.Join(s.Permissions.Secrets, ", ")))
	}
	if len(sel.Meta.SyncedTargets) > 0 {
		var targets []string
		for _, t := range sel.Meta.SyncedTargets {
			targets = append(targets, string(t.Client))
		}
		detail.WriteString(fmt.Sprintf("Synced To:   %s\n", strings.Join(targets, ", ")))
	}
	b.WriteString(m.styles.detailBox.Width(maxInt(m.width-4, 36)).Render(strings.TrimRight(detail.String(), "\n")))
	return b.String()
}

func (m Model) renderAuditView() string {
	var b strings.Builder
	filterLabel := "all"
	if st := auditStatusFilters[m.auditFilterIx]; st != "" {
		filterLabel = st
	}
	b.WriteString(m.styles.muted.Render(fmt.Sprintf("Filter status: [%s]  (press 'f' to cycle)", filterLabel)))
	b.WriteString("\n\n")

	if m.auditErr != nil {
		return b.String() + m.styles.bannerError.Render(fmt.Sprintf("Failed to query audit log: %v", m.auditErr))
	}
	if len(m.auditRecords) == 0 {
		return b.String() + m.styles.muted.Render("No audit records matching current filter.")
	}

	b.WriteString(m.styles.tableHeader.Render(fmt.Sprintf("  %-19s %-9s %-14s %-14s %-8s %-4s %s",
		"TIME", "CALLER", "SKILL", "TOOL", "STATUS", "EXIT", "DUR")))
	b.WriteString("\n")

	maxRows := maxInt(m.height-14, 5)
	start, end := visibleWindow(m.auditCursor, len(m.auditRecords), maxRows)
	for i := start; i < end; i++ {
		rec := m.auditRecords[i]
		ts := "-"
		if !rec.Timestamp.IsZero() {
			ts = rec.Timestamp.UTC().Format("2006-01-02 15:04:05")
		}
		prefix := "  "
		if i == m.auditCursor {
			prefix = "> "
		}
		statusBadge := m.renderStatusBadge(rec.Status)
		line := fmt.Sprintf("%s%-19s %-9s %-14s %-14s %s %-4d %dms",
			prefix,
			ts,
			truncateRunes(rec.Caller, 9),
			truncateRunes(rec.SkillName, 14),
			truncateRunes(rec.ToolName, 14),
			statusBadge,
			rec.ExitCode,
			rec.DurationMS,
		)
		if i == m.auditCursor {
			b.WriteString(m.styles.rowSelected.Render(line))
		} else {
			b.WriteString(m.styles.rowNormal.Render(line))
		}
		b.WriteString("\n")
	}

	if m.auditExpanded && len(m.auditRecords) > 0 {
		rec := m.auditRecords[m.auditCursor]
		var detail strings.Builder
		detail.WriteString(m.styles.detailTitle.Render(fmt.Sprintf("Audit #%d (%s/%s)", rec.ID, rec.SkillName, rec.ToolName)) + "\n")
		detail.WriteString("Args (redacted): " + truncateRunes(rec.ArgsJSON, maxInt(m.width-24, 30)) + "\n")
		if rec.ErrorMsg != "" {
			detail.WriteString("Error:           " + truncateRunes(rec.ErrorMsg, maxInt(m.width-24, 30)) + "\n")
		}
		b.WriteString(m.styles.detailBox.Width(maxInt(m.width-4, 36)).Render(strings.TrimRight(detail.String(), "\n")))
	}
	return b.String()
}

func (m Model) renderSecretsView() string {
	var b strings.Builder
	if m.secretsErr != nil {
		return m.styles.bannerError.Render(fmt.Sprintf("Failed to read secret vault metadata: %v", m.secretsErr))
	}
	if len(m.secrets) == 0 {
		return m.styles.muted.Render("No secrets stored in vault. Run `skrun secret set <KEY>` to add one.")
	}

	b.WriteString(m.styles.tableHeader.Render(fmt.Sprintf("  %-22s %-16s %-10s %s",
		"KEY", "SCOPE", "VALUE", "GRANTED_SKILLS")))
	b.WriteString("\n")

	for i, e := range m.secrets {
		grants := "(none)"
		if len(e.GrantedSkills) > 0 {
			grants = strings.Join(e.GrantedSkills, ", ")
		}
		prefix := "  "
		if i == m.secretCursor {
			prefix = "> "
		}
		// Plaintext values are strictly never shown in TUI (ADR-0013).
		line := fmt.Sprintf("%s%-22s %-16s %-10s %s",
			prefix,
			truncateRunes(e.Key, 22),
			truncateRunes(e.Scope, 16),
			maskedSecretDisplay,
			truncateRunes(grants, maxInt(m.width-56, 16)),
		)
		if i == m.secretCursor {
			b.WriteString(m.styles.rowSelected.Render(line))
		} else {
			b.WriteString(m.styles.rowNormal.Render(line))
		}
		b.WriteString("\n")
	}

	sel := m.secrets[m.secretCursor]
	updated := "-"
	if !sel.UpdatedAt.IsZero() {
		updated = sel.UpdatedAt.UTC().Format("2006-01-02 15:04:05Z")
	}
	detail := fmt.Sprintf("%s\nKey: %s | Scope: %s | Value: %s | Updated: %s",
		m.styles.detailTitle.Render("Secret Metadata (values are never displayed)"),
		sel.Key, sel.Scope, maskedSecretDisplay, updated,
	)
	b.WriteString(m.styles.detailBox.Width(maxInt(m.width-4, 36)).Render(detail))
	return b.String()
}

func (m Model) renderRuntimeView() string {
	var b strings.Builder

	if m.cfg.Runtime == nil {
		b.WriteString(m.styles.bannerWarn.Render("Container engine client is unavailable."))
		return b.String()
	}

	if m.runtimeHealthy && m.engineInfo != nil {
		b.WriteString(m.styles.badgeOK.Render("[OK]") + fmt.Sprintf(" Container Engine: %s (API %s, %s/%s)\n\n",
			m.engineInfo.ServerVersion, m.engineInfo.APIVersion, m.engineInfo.OSType, m.engineInfo.Architecture))
	} else if m.runtimeHealthy {
		b.WriteString(m.styles.badgeOK.Render("[OK]") + " Container Engine: connected\n\n")
	} else {
		errMsg := "unreachable"
		if m.runtimeErr != nil {
			errMsg = m.runtimeErr.Error()
		}
		b.WriteString(m.styles.badgeBlocked.Render("[FAIL]") + " Container Engine: " + errMsg + "\n\n")
	}

	if len(m.containers) == 0 {
		b.WriteString(m.styles.muted.Render("No skrun-managed containers currently present."))
		return b.String()
	}

	b.WriteString(m.styles.tableHeader.Render(fmt.Sprintf("  %-13s %-16s %-10s %s",
		"CONTAINER_ID", "SKILL", "STATE", "IMAGE")))
	b.WriteString("\n")

	for i, c := range m.containers {
		prefix := "  "
		if i == m.runtimeCursor {
			prefix = "> "
		}
		skillLabel := c.SkillName
		if skillLabel == "" {
			skillLabel = "-"
		}
		line := fmt.Sprintf("%s%-13s %-16s %-10s %s",
			prefix,
			truncateRunes(c.ID, 12),
			truncateRunes(skillLabel, 16),
			truncateRunes(c.State, 10),
			truncateRunes(c.Image, maxInt(m.width-48, 16)),
		)
		if i == m.runtimeCursor {
			b.WriteString(m.styles.rowSelected.Render(line))
		} else {
			b.WriteString(m.styles.rowNormal.Render(line))
		}
		b.WriteString("\n")
	}
	return b.String()
}

func (m Model) renderWorkflowModal() string {
	if len(m.skills) == 0 {
		return ""
	}
	item := m.skills[m.skillCursor]
	lines := strings.Split(strings.ReplaceAll(item.Package.Workflow, "\r\n", "\n"), "\n")
	maxLines := maxInt(m.height-10, 8)
	start := m.workflowScroll
	if start > len(lines)-1 {
		start = maxInt(len(lines)-1, 0)
	}
	end := minInt(start+maxLines, len(lines))

	var body strings.Builder
	body.WriteString(m.styles.detailTitle.Render("SKILL.md — "+item.Package.Spec.Name) + "\n\n")
	for _, l := range lines[start:end] {
		body.WriteString(truncateRunes(l, maxInt(m.width-8, 32)) + "\n")
	}
	return m.styles.detailBox.Width(maxInt(m.width-4, 36)).Render(strings.TrimRight(body.String(), "\n"))
}

func (m Model) renderConfirmBox(title, body, hint string) string {
	content := m.styles.detailTitle.Render(title) + "\n\n" + body + "\n\n" + m.styles.muted.Render(hint)
	return m.styles.detailBox.Width(maxInt(m.width-4, 36)).Render(content)
}

func (m Model) renderSkillPickerModal(title string) string {
	var b strings.Builder
	b.WriteString(m.styles.detailTitle.Render(title) + "\n\n")
	for i, name := range m.pickChoices {
		prefix := "  "
		if i == m.pickCursor {
			prefix = "> "
			b.WriteString(m.styles.rowSelected.Render(prefix + name))
		} else {
			b.WriteString(m.styles.rowNormal.Render(prefix + name))
		}
		b.WriteString("\n")
	}
	b.WriteString("\n" + m.styles.muted.Render("[↑/↓] select   [Enter] confirm   [Esc] cancel"))
	return m.styles.detailBox.Width(maxInt(m.width-4, 36)).Render(b.String())
}

func (m Model) renderStatusBadge(status string) string {
	padded := fmt.Sprintf("%-8s", status)
	switch status {
	case audit.StatusOK:
		return m.styles.badgeOK.Render(padded)
	case audit.StatusError:
		return m.styles.badgeError.Render(padded)
	case audit.StatusBlocked:
		return m.styles.badgeBlocked.Render(padded)
	default:
		return m.styles.badgeMuted.Render(padded)
	}
}

func (m Model) footerHints() string {
	if m.modal == modalWorkflowPreview {
		return "[↑/↓/PgUp/PgDn] scroll   [Enter/Esc/q] close SKILL.md"
	}
	if m.modal != modalNone {
		return "Modal active — press [Esc] to cancel"
	}
	base := "[1-4/Tab] switch   [↑/↓] move   [r] refresh   [q] quit"
	switch m.activeTab {
	case TabSkills:
		return base + "   [Enter/v] SKILL.md   [d] uninstall"
	case TabAudit:
		return base + "   [f] filter status   [Enter] details"
	case TabSecrets:
		return base + "   [g] grant   [x] revoke   [d] delete"
	case TabRuntime:
		return base + "   [p] purge exited containers"
	default:
		return base
	}
}

func (m Model) reloadCurrentTabCmd() tea.Cmd {
	switch m.activeTab {
	case TabSkills:
		return m.loadSkillsCmd()
	case TabAudit:
		return m.loadAuditCmd()
	case TabSecrets:
		return m.loadSecretsCmd()
	case TabRuntime:
		return m.loadRuntimeCmd()
	default:
		return nil
	}
}

func (m Model) loadSkillsCmd() tea.Cmd {
	return func() tea.Msg {
		if m.cfg.Skills == nil {
			return skillsLoadedMsg{}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		items, err := m.cfg.Skills.ListInstalled(ctx)
		return skillsLoadedMsg{items: items, err: err}
	}
}

func (m Model) loadAuditCmd() tea.Cmd {
	statusFilter := auditStatusFilters[m.auditFilterIx]
	return func() tea.Msg {
		if m.cfg.Audit == nil {
			return auditLoadedMsg{}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		items, err := m.cfg.Audit.Query(ctx, audit.QueryFilter{
			Status: statusFilter,
			Limit:  50,
		})
		return auditLoadedMsg{items: items, err: err}
	}
}

func (m Model) loadSecretsCmd() tea.Cmd {
	return func() tea.Msg {
		if m.cfg.Secrets == nil {
			return secretsLoadedMsg{}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		items, err := m.cfg.Secrets.List(ctx)
		return secretsLoadedMsg{items: items, err: err}
	}
}

func (m Model) loadRuntimeCmd() tea.Cmd {
	return func() tea.Msg {
		if m.cfg.Runtime == nil {
			return runtimeLoadedMsg{healthy: false}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := m.cfg.Runtime.HealthCheck(ctx); err != nil {
			return runtimeLoadedMsg{healthy: false, healthErr: err}
		}
		info, _ := m.cfg.Runtime.InspectEngine(ctx)
		containers, lerr := m.cfg.Runtime.ListManagedContainers(ctx)
		return runtimeLoadedMsg{
			healthy:    true,
			engineInfo: info,
			containers: containers,
			listErr:    lerr,
		}
	}
}

func (m Model) uninstallSkillCmd(name string) tea.Cmd {
	return func() tea.Msg {
		if m.cfg.Skills == nil {
			return actionResultMsg{err: fmt.Errorf("skill manager unavailable")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := m.cfg.Skills.Uninstall(ctx, name); err != nil {
			return actionResultMsg{err: err, reload: TabSkills}
		}
		return actionResultMsg{message: fmt.Sprintf("Uninstalled skill %q.", name), reload: TabSkills}
	}
}

func (m Model) grantSecretCmd(skillName, key string) tea.Cmd {
	return func() tea.Msg {
		if m.cfg.Secrets == nil {
			return actionResultMsg{err: fmt.Errorf("secret vault unavailable")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := m.cfg.Secrets.Grant(ctx, skillName, key); err != nil {
			return actionResultMsg{err: err, reload: TabSecrets}
		}
		return actionResultMsg{message: fmt.Sprintf("Granted %q to skill %q.", key, skillName), reload: TabSecrets}
	}
}

func (m Model) revokeSecretCmd(skillName, key string) tea.Cmd {
	return func() tea.Msg {
		if m.cfg.Secrets == nil {
			return actionResultMsg{err: fmt.Errorf("secret vault unavailable")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := m.cfg.Secrets.Revoke(ctx, skillName, key); err != nil {
			return actionResultMsg{err: err, reload: TabSecrets}
		}
		return actionResultMsg{message: fmt.Sprintf("Revoked %q from skill %q.", key, skillName), reload: TabSecrets}
	}
}

func (m Model) deleteSecretCmd(key, scope string) tea.Cmd {
	return func() tea.Msg {
		if m.cfg.Secrets == nil {
			return actionResultMsg{err: fmt.Errorf("secret vault unavailable")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var err error
		if strings.HasPrefix(scope, "skill:") {
			err = m.cfg.Secrets.DeleteForSkill(ctx, strings.TrimPrefix(scope, "skill:"), key)
		} else {
			err = m.cfg.Secrets.Delete(ctx, key)
		}
		if err != nil {
			return actionResultMsg{err: err, reload: TabSecrets}
		}
		return actionResultMsg{message: fmt.Sprintf("Deleted secret %q (%s).", key, scope), reload: TabSecrets}
	}
}

func (m Model) purgeZombiesCmd() tea.Cmd {
	return func() tea.Msg {
		if m.cfg.Runtime == nil {
			return actionResultMsg{err: fmt.Errorf("container runtime unavailable")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		removed, err := m.cfg.Runtime.PurgeManagedContainers(ctx, false)
		if err != nil {
			return actionResultMsg{err: err, reload: TabRuntime}
		}
		return actionResultMsg{message: fmt.Sprintf("Purged %d exited managed container(s).", removed), reload: TabRuntime}
	}
}

func (m Model) installedSkillNames() []string {
	names := make([]string, 0, len(m.skills))
	for _, item := range m.skills {
		if item != nil && item.Package != nil && item.Package.Spec != nil {
			names = append(names, item.Package.Spec.Name)
		}
	}
	return names
}

func clampCursor(cursor, length int) int {
	if length <= 0 || cursor < 0 {
		return 0
	}
	if cursor >= length {
		return length - 1
	}
	return cursor
}

func visibleWindow(cursor, total, maxRows int) (int, int) {
	if total <= maxRows {
		return 0, total
	}
	start := cursor - maxRows/2
	if start < 0 {
		start = 0
	}
	end := start + maxRows
	if end > total {
		end = total
		start = end - maxRows
	}
	return start, end
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(r[:maxRunes])
	}
	return string(r[:maxRunes-3]) + "..."
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

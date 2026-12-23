package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/tohku/skrun/internal/audit"
	"github.com/tohku/skrun/internal/registry"
	"github.com/tohku/skrun/internal/runtime"
	"github.com/tohku/skrun/internal/secret"
	"github.com/tohku/skrun/internal/spec"
)

type mockSkillManager struct {
	items       []*registry.InstalledSkill
	uninstalled []string
}

func (m *mockSkillManager) ListInstalled(ctx context.Context) ([]*registry.InstalledSkill, error) {
	return m.items, nil
}

func (m *mockSkillManager) Uninstall(ctx context.Context, name string) error {
	m.uninstalled = append(m.uninstalled, name)
	var kept []*registry.InstalledSkill
	for _, it := range m.items {
		if it.Package.Spec.Name != name {
			kept = append(kept, it)
		}
	}
	m.items = kept
	return nil
}

type mockAuditReader struct {
	records    []audit.Record
	lastFilter audit.QueryFilter
}

func (m *mockAuditReader) Query(ctx context.Context, filter audit.QueryFilter) ([]audit.Record, error) {
	m.lastFilter = filter
	var out []audit.Record
	for _, r := range m.records {
		if filter.Status != "" && r.Status != filter.Status {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

type mockSecretManager struct {
	entries []secret.EntryMeta
	granted [][2]string
	revoked [][2]string
	deleted []string
}

func (m *mockSecretManager) List(ctx context.Context) ([]secret.EntryMeta, error) {
	return m.entries, nil
}

func (m *mockSecretManager) Grant(ctx context.Context, skillName, key string) error {
	m.granted = append(m.granted, [2]string{skillName, key})
	for i := range m.entries {
		if m.entries[i].Key == key && m.entries[i].Scope == secret.ScopeGlobal {
			m.entries[i].GrantedSkills = append(m.entries[i].GrantedSkills, skillName)
		}
	}
	return nil
}

func (m *mockSecretManager) Revoke(ctx context.Context, skillName, key string) error {
	m.revoked = append(m.revoked, [2]string{skillName, key})
	for i := range m.entries {
		if m.entries[i].Key == key && m.entries[i].Scope == secret.ScopeGlobal {
			m.entries[i].GrantedSkills = nil
		}
	}
	return nil
}

func (m *mockSecretManager) Delete(ctx context.Context, key string) error {
	m.deleted = append(m.deleted, key)
	var kept []secret.EntryMeta
	for _, e := range m.entries {
		if !(e.Key == key && e.Scope == secret.ScopeGlobal) {
			kept = append(kept, e)
		}
	}
	m.entries = kept
	return nil
}

func (m *mockSecretManager) DeleteForSkill(ctx context.Context, skillName, key string) error {
	m.deleted = append(m.deleted, skillName+":"+key)
	return nil
}

type mockRuntimeInspector struct {
	info       *runtime.EngineInfo
	containers []runtime.ManagedContainer
	purged     int
}

func (m *mockRuntimeInspector) HealthCheck(ctx context.Context) error { return nil }
func (m *mockRuntimeInspector) InspectEngine(ctx context.Context) (*runtime.EngineInfo, error) {
	return m.info, nil
}
func (m *mockRuntimeInspector) ListManagedContainers(ctx context.Context) ([]runtime.ManagedContainer, error) {
	return m.containers, nil
}
func (m *mockRuntimeInspector) PurgeManagedContainers(ctx context.Context, includeRunning bool) (int, error) {
	m.purged++
	return 2, nil
}

func runCmd(m Model, cmd tea.Cmd) Model {
	if cmd == nil {
		return m
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, c := range batch {
			m = runCmd(m, c)
		}
		return m
	}
	updated, nextCmd := m.Update(msg)
	out := updated.(Model)
	if nextCmd != nil {
		return runCmd(out, nextCmd)
	}
	return out
}

func sendKey(m Model, k string) Model {
	var km tea.KeyMsg
	switch k {
	case "enter":
		km = tea.KeyMsg{Type: tea.KeyEnter}
	case "esc":
		km = tea.KeyMsg{Type: tea.KeyEsc}
	case "tab":
		km = tea.KeyMsg{Type: tea.KeyTab}
	default:
		km = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
	}
	updated, cmd := m.Update(km)
	return runCmd(updated.(Model), cmd)
}

func TestTUI_FourViewsInteractionsAndZeroPlaintextSecrets(t *testing.T) {
	skillsMgr := &mockSkillManager{
		items: []*registry.InstalledSkill{
			{
				Package: &registry.SkillPackage{
					Spec: &spec.SkillSpec{
						Name:        "media-kit",
						Version:     "1.0.0",
						Description: "FFmpeg toolkit",
						Image:       "jrottenberg/ffmpeg:6-alpine",
						Mode:        spec.ModeCommand,
						Permissions: spec.Permissions{
							Network:   spec.NetworkNone,
							Workspace: spec.WorkspaceReadWrite,
							MemoryMB:  512,
							CPUs:      2.0,
						},
						Tools: []spec.ToolSpec{{Name: "probe_video"}},
					},
					Workflow: "# Media Kit Workflow\nAlways probe first.",
				},
			},
		},
	}

	auditReader := &mockAuditReader{
		records: []audit.Record{
			{
				ID:         2,
				Timestamp:  time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC),
				Caller:     audit.CallerMCPStdio,
				SkillName:  "media-kit",
				ToolName:   "egress_proxy",
				ArgsJSON:   `{"host":"evil.example.com"}`,
				Status:     audit.StatusBlocked,
				ExitCode:   403,
				DurationMS: 1,
				ErrorMsg:   "outbound domain denied",
			},
			{
				ID:         1,
				Timestamp:  time.Date(2026, 12, 22, 9, 59, 0, 0, time.UTC),
				Caller:     audit.CallerCLI,
				SkillName:  "media-kit",
				ToolName:   "probe_video",
				ArgsJSON:   `{"input":"demo.mp4"}`,
				Status:     audit.StatusOK,
				ExitCode:   0,
				DurationMS: 45,
			},
		},
	}

	secretsMgr := &mockSecretManager{
		entries: []secret.EntryMeta{
			{
				Key:       "GITHUB_TOKEN",
				Scope:     secret.ScopeGlobal,
				UpdatedAt: time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC),
			},
		},
	}

	runtimeInsp := &mockRuntimeInspector{
		info: &runtime.EngineInfo{
			ServerVersion: "29.10.2",
			APIVersion:    "1.57",
			OSType:        "linux",
			Architecture:  "amd64",
		},
		containers: []runtime.ManagedContainer{
			{
				ID:        "ctr123456789",
				SkillName: "media-kit",
				Mode:      spec.ModeCommand,
				Image:     "jrottenberg/ffmpeg:6-alpine",
				State:     "exited",
			},
		},
	}

	m := NewModel(Config{
		Skills:  skillsMgr,
		Audit:   auditReader,
		Secrets: secretsMgr,
		Runtime: runtimeInsp,
		Version: "0.3.0",
	})
	m = runCmd(m, m.Init())

	// 1. Skills tab renders installed skill and opens/closes SKILL.md workflow preview.
	view1 := m.View()
	if !strings.Contains(view1, "media-kit") || !strings.Contains(view1, "jrottenberg/ffmpeg:6-alpine") {
		t.Fatalf("Skills view missing expected content:\n%s", view1)
	}
	m = sendKey(m, "v")
	if !strings.Contains(m.View(), "Always probe first.") {
		t.Errorf("expected SKILL.md preview modal content, got:\n%s", m.View())
	}
	m = sendKey(m, "esc")

	// 2. Audit tab cycles status filter to "blocked" and expands detail panel.
	m = sendKey(m, "2")
	m = sendKey(m, "f")
	if auditReader.lastFilter.Status != audit.StatusBlocked {
		t.Errorf("audit status filter = %q, want %q", auditReader.lastFilter.Status, audit.StatusBlocked)
	}
	m = sendKey(m, "enter")
	auditView := m.View()
	if !strings.Contains(auditView, "evil.example.com") || !strings.Contains(auditView, "blocked") {
		t.Errorf("Audit expanded view missing details:\n%s", auditView)
	}

	// 3. Secrets tab masks values, supports Grant -> Revoke -> Delete, and never shows plaintext.
	m = sendKey(m, "3")
	secView := m.View()
	if !strings.Contains(secView, "GITHUB_TOKEN") || !strings.Contains(secView, maskedSecretDisplay) {
		t.Errorf("Secrets view missing masked entry:\n%s", secView)
	}
	m = sendKey(m, "g")     // open skill picker
	m = sendKey(m, "enter") // grant GITHUB_TOKEN to media-kit
	if len(secretsMgr.granted) != 1 || secretsMgr.granted[0] != [2]string{"media-kit", "GITHUB_TOKEN"} {
		t.Fatalf("unexpected secret grants: %+v", secretsMgr.granted)
	}
	m = sendKey(m, "x")     // open revoke picker
	m = sendKey(m, "enter") // revoke from media-kit
	if len(secretsMgr.revoked) != 1 {
		t.Fatalf("expected 1 revoke, got %+v", secretsMgr.revoked)
	}
	m = sendKey(m, "d")
	m = sendKey(m, "y")
	if len(secretsMgr.deleted) != 1 || secretsMgr.deleted[0] != "GITHUB_TOKEN" {
		t.Fatalf("expected GITHUB_TOKEN deleted, got %+v", secretsMgr.deleted)
	}

	// 4. Runtime tab shows engine info, managed container, and purges zombies on 'p'.
	m = sendKey(m, "4")
	rtView := m.View()
	if !strings.Contains(rtView, "29.10.2") || !strings.Contains(rtView, "ctr123456789") {
		t.Errorf("Runtime view missing engine/container info:\n%s", rtView)
	}
	m = sendKey(m, "p")
	if runtimeInsp.purged != 1 || !strings.Contains(m.View(), "Purged 2 exited") {
		t.Errorf("expected zombie purge action, purged=%d view:\n%s", runtimeInsp.purged, m.View())
	}

	// 5. Skills uninstall confirmation & narrow terminal resize stay clean.
	m = sendKey(m, "1")
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 58, Height: 18})
	m = updated.(Model)
	m = sendKey(m, "d")
	m = sendKey(m, "y")
	if len(skillsMgr.uninstalled) != 1 || skillsMgr.uninstalled[0] != "media-kit" {
		t.Errorf("expected media-kit uninstalled, got %+v", skillsMgr.uninstalled)
	}
	_ = m.View()
}

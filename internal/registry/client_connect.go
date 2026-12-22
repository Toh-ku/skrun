package registry

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// First-wave supported AI coding agent client IDs per ADR-0012.
	ClientClaude ClientID = "claude"
	ClientCursor ClientID = "cursor"
	ClientCodex  ClientID = "codex"
	ClientGemini ClientID = "gemini"

	// DefaultGatewayHTTPURL is used when connecting a client over Streamable HTTP without --url.
	DefaultGatewayHTTPURL = "http://127.0.0.1:8765/mcp"

	managedServerKey = "skrun"
	backupSuffix     = ".skrun.bak"
)

var (
	// ErrClientNotFound is returned when a requested client ID is not registered.
	ErrClientNotFound = errors.New("unsupported client")
	// ErrCorruptedClientConfig is returned when an existing client config cannot be parsed safely.
	ErrCorruptedClientConfig = errors.New("existing client configuration is corrupted; refusing to overwrite")
)

// ClientConnectOptions configures how skrun registers itself as an MCP server in a client config.
type ClientConnectOptions struct {
	Transport string // "stdio" (default) or "http"
	Command   string // skrun executable path for stdio mode (defaults to "skrun")
	Workspace string // optional explicit --workspace argument for stdio mode
	URL       string // Streamable HTTP endpoint URL for http mode
	AuthToken string // optional static Bearer token header for http mode
	DryRun    bool   // preview changes without modifying disk
}

// ConnectorStatus reports detection and skrun MCP registration status for a single AI client.
type ConnectorStatus struct {
	ID           ClientID `json:"id"`
	DisplayName  string   `json:"display_name"`
	Format       string   `json:"format"` // "json" or "toml"
	ConfigPath   string   `json:"config_path"`
	SkillsDir    string   `json:"skills_dir"`
	Detected     bool     `json:"detected"`
	ConfigExists bool     `json:"config_exists"`
	Connected    bool     `json:"connected"`
	Transport    string   `json:"transport,omitempty"`
	Detail       string   `json:"detail,omitempty"`
}

// ConnectResult summarizes the outcome (or dry-run preview) of Connect or Disconnect.
type ConnectResult struct {
	Client     ClientID `json:"client"`
	ConfigPath string   `json:"config_path"`
	BackupPath string   `json:"backup_path,omitempty"`
	DryRun     bool     `json:"dry_run"`
	Changed    bool     `json:"changed"`
	Preview    string   `json:"preview,omitempty"`
}

// ClientConnector manages lossless, idempotent MCP server registration in an AI client's config file.
type ClientConnector interface {
	ID() ClientID
	DisplayName() string
	ConfigPath() string
	SkillsDir() string
	Status() (ConnectorStatus, error)
	Connect(opts ClientConnectOptions) (*ConnectResult, error)
	Disconnect(dryRun bool) (*ConnectResult, error)
}

// DefaultClientConnectors returns connectors for Claude Code, Cursor, Codex CLI, and Gemini CLI
// anchored under homeDir (defaulting to os.UserHomeDir() when empty).
func DefaultClientConnectors(homeDir string) ([]ClientConnector, error) {
	home := strings.TrimSpace(homeDir)
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("resolve user home directory: %w", err)
		}
	} else {
		abs, err := filepath.Abs(home)
		if err != nil {
			return nil, fmt.Errorf("resolve home directory %q: %w", homeDir, err)
		}
		home = filepath.Clean(abs)
	}

	return []ClientConnector{
		&jsonClientConnector{
			id:          ClientClaude,
			displayName: "Claude Code",
			configPath:  filepath.Join(home, ".claude.json"),
			detectPaths: []string{filepath.Join(home, ".claude.json"), filepath.Join(home, ".claude")},
			skillsDir:   filepath.Join(home, ".claude", "skills"),
			httpURLKey:  "url",
			includeType: true,
		},
		&jsonClientConnector{
			id:          ClientCursor,
			displayName: "Cursor",
			configPath:  filepath.Join(home, ".cursor", "mcp.json"),
			detectPaths: []string{filepath.Join(home, ".cursor")},
			skillsDir:   filepath.Join(home, ".cursor", "skills"),
			httpURLKey:  "url",
			includeType: false,
		},
		&tomlClientConnector{
			id:          ClientCodex,
			displayName: "OpenAI Codex CLI",
			configPath:  filepath.Join(home, ".codex", "config.toml"),
			detectPaths: []string{filepath.Join(home, ".codex")},
			skillsDir:   filepath.Join(home, ".codex", "skills"),
		},
		&jsonClientConnector{
			id:          ClientGemini,
			displayName: "Gemini CLI",
			configPath:  filepath.Join(home, ".gemini", "settings.json"),
			detectPaths: []string{filepath.Join(home, ".gemini")},
			skillsDir:   filepath.Join(home, ".gemini", "skills"),
			httpURLKey:  "httpUrl",
			includeType: false,
		},
	}, nil
}

// FindClientConnector looks up a connector by case-insensitive ClientID.
func FindClientConnector(connectors []ClientConnector, id string) (ClientConnector, error) {
	target := ClientID(strings.ToLower(strings.TrimSpace(id)))
	for _, c := range connectors {
		if c.ID() == target {
			return c, nil
		}
	}
	return nil, fmt.Errorf("%w %q (supported: claude, cursor, codex, gemini)", ErrClientNotFound, id)
}

func normalizeConnectOptions(opts ClientConnectOptions) (ClientConnectOptions, error) {
	out := opts
	out.Transport = strings.ToLower(strings.TrimSpace(out.Transport))
	if out.Transport == "" {
		out.Transport = "stdio"
	}
	switch out.Transport {
	case "stdio":
		out.Command = strings.TrimSpace(out.Command)
		if out.Command == "" {
			out.Command = "skrun"
		}
		out.Workspace = strings.TrimSpace(out.Workspace)
	case "http":
		out.URL = strings.TrimSpace(out.URL)
		if out.URL == "" {
			out.URL = DefaultGatewayHTTPURL
		}
		if !strings.HasPrefix(out.URL, "http://") && !strings.HasPrefix(out.URL, "https://") {
			return out, fmt.Errorf("invalid --url %q: must start with http:// or https://", out.URL)
		}
	default:
		return out, fmt.Errorf("unsupported transport %q (expected stdio or http)", out.Transport)
	}
	return out, nil
}

func buildStdioArgs(workspace string) []string {
	if workspace == "" {
		return []string{"serve"}
	}
	return []string{"serve", "--workspace", workspace}
}

func anyPathExists(paths []string) bool {
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

func backupExistingFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("read existing config for backup: %w", err)
	}
	bakPath := path + backupSuffix
	if err := writeFileAtomic(bakPath, raw, 0o600); err != nil {
		return "", fmt.Errorf("write config backup %q: %w", bakPath, err)
	}
	return bakPath, nil
}

// --- JSON Connector (Claude Code, Cursor, Gemini CLI) ---

type jsonClientConnector struct {
	id          ClientID
	displayName string
	configPath  string
	detectPaths []string
	skillsDir   string
	httpURLKey  string
	includeType bool
}

func (c *jsonClientConnector) ID() ClientID        { return c.id }
func (c *jsonClientConnector) DisplayName() string { return c.displayName }
func (c *jsonClientConnector) ConfigPath() string  { return c.configPath }
func (c *jsonClientConnector) SkillsDir() string   { return c.skillsDir }

func (c *jsonClientConnector) Status() (ConnectorStatus, error) {
	st := ConnectorStatus{
		ID:          c.id,
		DisplayName: c.displayName,
		Format:      "json",
		ConfigPath:  c.configPath,
		SkillsDir:   c.skillsDir,
		Detected:    anyPathExists(c.detectPaths),
	}

	root, exists, err := c.readConfig()
	if err != nil {
		st.ConfigExists = true
		st.Detail = err.Error()
		return st, nil
	}
	st.ConfigExists = exists
	if !exists {
		return st, nil
	}

	servers, ok := root["mcpServers"].(map[string]any)
	if !ok {
		return st, nil
	}
	entry, ok := servers[managedServerKey].(map[string]any)
	if !ok {
		return st, nil
	}

	st.Connected = true
	if cmd, ok := entry["command"].(string); ok && cmd != "" {
		st.Transport = "stdio"
		st.Detail = cmd
	} else if u, ok := entry[c.httpURLKey].(string); ok && u != "" {
		st.Transport = "http"
		st.Detail = u
	} else if u, ok := entry["url"].(string); ok && u != "" {
		st.Transport = "http"
		st.Detail = u
	}
	return st, nil
}

func (c *jsonClientConnector) Connect(rawOpts ClientConnectOptions) (*ConnectResult, error) {
	opts, err := normalizeConnectOptions(rawOpts)
	if err != nil {
		return nil, err
	}

	root, exists, err := c.readConfig()
	if err != nil {
		return nil, err
	}

	var servers map[string]any
	if existingServers, present := root["mcpServers"]; present && existingServers != nil {
		casted, ok := existingServers.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: \"mcpServers\" in %q is not a JSON object", ErrCorruptedClientConfig, c.configPath)
		}
		servers = casted
	} else {
		servers = make(map[string]any)
	}

	entry := c.buildEntry(opts, false)
	previewEntry := c.buildEntry(opts, true)

	servers[managedServerKey] = entry
	root["mcpServers"] = servers

	encoded, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal %s config: %w", c.id, err)
	}
	encoded = append(encoded, '\n')

	previewBytes, _ := json.MarshalIndent(map[string]any{
		"mcpServers": map[string]any{managedServerKey: previewEntry},
	}, "", "  ")

	res := &ConnectResult{
		Client:     c.id,
		ConfigPath: c.configPath,
		DryRun:     opts.DryRun,
		Changed:    true,
		Preview:    string(previewBytes),
	}
	if opts.DryRun {
		return res, nil
	}

	if exists {
		bakPath, berr := backupExistingFile(c.configPath)
		if berr != nil {
			return nil, berr
		}
		res.BackupPath = bakPath
	}

	if err := os.MkdirAll(filepath.Dir(c.configPath), 0o755); err != nil {
		return nil, fmt.Errorf("create config directory for %s: %w", c.id, err)
	}
	if err := writeFileAtomic(c.configPath, encoded, 0o600); err != nil {
		return nil, fmt.Errorf("write %s config %q: %w", c.id, c.configPath, err)
	}
	return res, nil
}

func (c *jsonClientConnector) Disconnect(dryRun bool) (*ConnectResult, error) {
	root, exists, err := c.readConfig()
	if err != nil {
		return nil, err
	}
	res := &ConnectResult{
		Client:     c.id,
		ConfigPath: c.configPath,
		DryRun:     dryRun,
		Changed:    false,
	}
	if !exists {
		return res, nil
	}

	servers, ok := root["mcpServers"].(map[string]any)
	if !ok {
		return res, nil
	}
	if _, present := servers[managedServerKey]; !present {
		return res, nil
	}

	delete(servers, managedServerKey)
	res.Changed = true
	res.Preview = fmt.Sprintf("remove mcpServers.%s from %s", managedServerKey, c.configPath)
	if dryRun {
		return res, nil
	}

	bakPath, berr := backupExistingFile(c.configPath)
	if berr != nil {
		return nil, berr
	}
	res.BackupPath = bakPath

	encoded, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal %s config: %w", c.id, err)
	}
	encoded = append(encoded, '\n')
	if err := writeFileAtomic(c.configPath, encoded, 0o600); err != nil {
		return nil, fmt.Errorf("write %s config %q: %w", c.id, c.configPath, err)
	}
	return res, nil
}

func (c *jsonClientConnector) buildEntry(opts ClientConnectOptions, redactToken bool) map[string]any {
	if opts.Transport == "http" {
		entry := map[string]any{
			c.httpURLKey: opts.URL,
		}
		if c.includeType {
			entry["type"] = "http"
		}
		if opts.AuthToken != "" {
			tok := opts.AuthToken
			if redactToken {
				tok = "[REDACTED]"
			}
			entry["headers"] = map[string]any{
				"Authorization": "Bearer " + tok,
			}
		}
		return entry
	}

	entry := map[string]any{
		"command": opts.Command,
		"args":    buildStdioArgs(opts.Workspace),
	}
	if c.includeType {
		entry["type"] = "stdio"
	}
	return entry
}

func (c *jsonClientConnector) readConfig() (map[string]any, bool, error) {
	raw, err := os.ReadFile(c.configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return make(map[string]any), false, nil
		}
		return nil, false, fmt.Errorf("read %s config %q: %w", c.id, c.configPath, err)
	}
	if strings.TrimSpace(string(raw)) == "" {
		return make(map[string]any), true, nil
	}

	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, true, fmt.Errorf("%w (%s): %v", ErrCorruptedClientConfig, c.configPath, err)
	}
	obj, ok := parsed.(map[string]any)
	if !ok {
		return nil, true, fmt.Errorf("%w (%s): top-level JSON value must be an object", ErrCorruptedClientConfig, c.configPath)
	}
	return obj, true, nil
}

// --- Lossless TOML Connector (OpenAI Codex CLI: ~/.codex/config.toml) ---

type tomlClientConnector struct {
	id          ClientID
	displayName string
	configPath  string
	detectPaths []string
	skillsDir   string
}

func (c *tomlClientConnector) ID() ClientID        { return c.id }
func (c *tomlClientConnector) DisplayName() string { return c.displayName }
func (c *tomlClientConnector) ConfigPath() string  { return c.configPath }
func (c *tomlClientConnector) SkillsDir() string   { return c.skillsDir }

func (c *tomlClientConnector) Status() (ConnectorStatus, error) {
	st := ConnectorStatus{
		ID:          c.id,
		DisplayName: c.displayName,
		Format:      "toml",
		ConfigPath:  c.configPath,
		SkillsDir:   c.skillsDir,
		Detected:    anyPathExists(c.detectPaths),
	}

	raw, err := os.ReadFile(c.configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return st, nil
		}
		st.ConfigExists = true
		st.Detail = err.Error()
		return st, nil
	}
	st.ConfigExists = true

	if err := validateBasicTOML(string(raw)); err != nil {
		st.Detail = err.Error()
		return st, nil
	}

	sectionLines, found := extractTOMLManagedSection(string(raw))
	if !found {
		return st, nil
	}
	st.Connected = true
	for _, line := range sectionLines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "command") {
			if _, val, ok := strings.Cut(trimmed, "="); ok {
				st.Transport = "stdio"
				st.Detail = unquoteTOMLValue(val)
				break
			}
		}
		if strings.HasPrefix(trimmed, "url") {
			if _, val, ok := strings.Cut(trimmed, "="); ok {
				st.Transport = "http"
				st.Detail = unquoteTOMLValue(val)
				break
			}
		}
	}
	return st, nil
}

func (c *tomlClientConnector) Connect(rawOpts ClientConnectOptions) (*ConnectResult, error) {
	opts, err := normalizeConnectOptions(rawOpts)
	if err != nil {
		return nil, err
	}

	var (
		existing string
		exists   bool
	)
	raw, err := os.ReadFile(c.configPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read %s config %q: %w", c.id, c.configPath, err)
		}
	} else {
		exists = true
		existing = string(raw)
		if verr := validateBasicTOML(existing); verr != nil {
			return nil, fmt.Errorf("%w (%s): %v", ErrCorruptedClientConfig, c.configPath, verr)
		}
	}

	block := renderCodexTOMLBlock(opts, false)
	previewBlock := renderCodexTOMLBlock(opts, true)

	cleaned, _ := removeTOMLManagedSections(existing)
	var updated string
	if strings.TrimSpace(cleaned) == "" {
		updated = block + "\n"
	} else {
		updated = strings.TrimRight(cleaned, "\r\n") + "\n\n" + block + "\n"
	}

	res := &ConnectResult{
		Client:     c.id,
		ConfigPath: c.configPath,
		DryRun:     opts.DryRun,
		Changed:    true,
		Preview:    previewBlock,
	}
	if opts.DryRun {
		return res, nil
	}

	if exists {
		bakPath, berr := backupExistingFile(c.configPath)
		if berr != nil {
			return nil, berr
		}
		res.BackupPath = bakPath
	}
	if err := os.MkdirAll(filepath.Dir(c.configPath), 0o755); err != nil {
		return nil, fmt.Errorf("create config directory for %s: %w", c.id, err)
	}
	if err := writeFileAtomic(c.configPath, []byte(updated), 0o600); err != nil {
		return nil, fmt.Errorf("write %s config %q: %w", c.id, c.configPath, err)
	}
	return res, nil
}

func (c *tomlClientConnector) Disconnect(dryRun bool) (*ConnectResult, error) {
	res := &ConnectResult{
		Client:     c.id,
		ConfigPath: c.configPath,
		DryRun:     dryRun,
		Changed:    false,
	}
	raw, err := os.ReadFile(c.configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return res, nil
		}
		return nil, fmt.Errorf("read %s config %q: %w", c.id, c.configPath, err)
	}
	existing := string(raw)
	if verr := validateBasicTOML(existing); verr != nil {
		return nil, fmt.Errorf("%w (%s): %v", ErrCorruptedClientConfig, c.configPath, verr)
	}

	cleaned, removed := removeTOMLManagedSections(existing)
	if !removed {
		return res, nil
	}

	res.Changed = true
	res.Preview = fmt.Sprintf("remove [mcp_servers.%s] from %s", managedServerKey, c.configPath)
	if dryRun {
		return res, nil
	}

	bakPath, berr := backupExistingFile(c.configPath)
	if berr != nil {
		return nil, berr
	}
	res.BackupPath = bakPath

	var finalContent string
	if strings.TrimSpace(cleaned) != "" {
		finalContent = strings.TrimRight(cleaned, "\r\n") + "\n"
	}
	if err := writeFileAtomic(c.configPath, []byte(finalContent), 0o600); err != nil {
		return nil, fmt.Errorf("write %s config %q: %w", c.id, c.configPath, err)
	}
	return res, nil
}

func renderCodexTOMLBlock(opts ClientConnectOptions, redactToken bool) string {
	var b strings.Builder
	b.WriteString("[mcp_servers." + managedServerKey + "]\n")
	if opts.Transport == "http" {
		b.WriteString("url = " + strconv.Quote(opts.URL))
		if opts.AuthToken != "" {
			tok := opts.AuthToken
			if redactToken {
				tok = "[REDACTED]"
			}
			b.WriteString("\n\n[mcp_servers." + managedServerKey + ".http_headers]\n")
			b.WriteString("Authorization = " + strconv.Quote("Bearer "+tok))
		}
		return b.String()
	}

	args := buildStdioArgs(opts.Workspace)
	quotedArgs := make([]string, len(args))
	for i, a := range args {
		quotedArgs[i] = strconv.Quote(a)
	}
	b.WriteString("command = " + strconv.Quote(opts.Command) + "\n")
	b.WriteString("args = [" + strings.Join(quotedArgs, ", ") + "]")
	return b.String()
}

func parseTOMLHeader(line string) (header string, isHeader bool, err error) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "[") {
		return "", false, nil
	}
	// Strip inline trailing comment outside brackets if present.
	body := trimmed
	if strings.HasPrefix(body, "[[") {
		end := strings.Index(body, "]]")
		if end == -1 {
			return "", true, fmt.Errorf("unterminated TOML array table header %q", trimmed)
		}
		return strings.TrimSpace(body[2:end]), true, nil
	}
	end := strings.Index(body, "]")
	if end == -1 {
		return "", true, fmt.Errorf("unterminated TOML table header %q", trimmed)
	}
	return strings.TrimSpace(body[1:end]), true, nil
}

func isManagedTOMLHeader(header string) bool {
	target := "mcp_servers." + managedServerKey
	return header == target || strings.HasPrefix(header, target+".")
}

func validateBasicTOML(content string) error {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") {
			if _, _, err := parseTOMLHeader(trimmed); err != nil {
				return fmt.Errorf("line %d: %w", i+1, err)
			}
		}
	}
	return nil
}

func extractTOMLManagedSection(content string) ([]string, bool) {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var (
		inManaged bool
		found     bool
		collected []string
	)
	for _, line := range lines {
		header, isHdr, err := parseTOMLHeader(line)
		if err == nil && isHdr {
			inManaged = isManagedTOMLHeader(header)
			if inManaged {
				found = true
			}
			continue
		}
		if inManaged {
			collected = append(collected, line)
		}
	}
	return collected, found
}

func removeTOMLManagedSections(content string) (string, bool) {
	if content == "" {
		return "", false
	}
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var (
		out       []string
		inManaged bool
		removed   bool
	)
	for _, line := range lines {
		header, isHdr, err := parseTOMLHeader(line)
		if err == nil && isHdr {
			if isManagedTOMLHeader(header) {
				inManaged = true
				removed = true
				continue
			}
			inManaged = false
		}
		if !inManaged {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n"), removed
}

func unquoteTOMLValue(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if idx := strings.Index(trimmed, " #"); idx != -1 {
		trimmed = strings.TrimSpace(trimmed[:idx])
	}
	if u, err := strconv.Unquote(trimmed); err == nil {
		return u
	}
	return strings.Trim(trimmed, `"'`)
}

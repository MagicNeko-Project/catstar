package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MagicNeko-Project/syncd/internal/identity"
)

const (
	AppName      = "syncd"
	AppEnvPrefix = "SYNCD"

	DefaultSyncthingBin    = "syncthing"
	DefaultStrelaysrvBin   = "strelaysrv"
	DefaultConfigDir       = "/etc/" + AppName
	DefaultRuntimeDir      = "/run/" + AppName + "/runtime"
	DefaultRelayListen     = ":22067"
	DefaultRelayProtocol   = "tcp"
	DefaultRescanInterval  = time.Hour
	DefaultMaxConflicts    = 10
	DefaultMinDiskFreeSpec = "1%"
	DefaultCompression     = "metadata"

	FolderModeSync             = "sync"
	FolderModeSend             = "send"
	FolderModeReceive          = "receive"
	FolderModeReceiveEncrypted = "receive_encrypted"

	VersioningTrashcan  = "trashcan"
	VersioningSimple    = "simple"
	VersioningStaggered = "staggered"

	DefaultVersioningKeep            = 5
	DefaultVersioningCleanoutDays    = 0
	DefaultVersioningStaggeredMaxAge = 365
	DefaultVersioningCleanupInterval = time.Hour
)

// Kind identifies the service role declared by a configuration document.
type Kind string

const (
	KindNode  Kind = "node"
	KindRelay Kind = "relay"
)

// ParseKind validates and normalizes a raw configuration kind value.
func ParseKind(raw string) (Kind, error) {
	trimmed := strings.TrimSpace(raw)
	switch Kind(trimmed) {
	case KindNode:
		return KindNode, nil
	case KindRelay:
		return KindRelay, nil
	case "":
		return "", fmt.Errorf("kind is required (must be %q or %q)", KindNode, KindRelay)
	default:
		return "", fmt.Errorf("unsupported kind %q (must be %q or %q)", trimmed, KindNode, KindRelay)
	}
}

// KindMismatchError reports that a configuration document has a different kind
// than required by the caller or command.
type KindMismatchError struct {
	Path     string
	Got      Kind
	Expected Kind
}

func (e *KindMismatchError) Error() string {
	if e.Path != "" {
		return fmt.Sprintf("config %q has kind %q, expected %q", e.Path, e.Got, e.Expected)
	}
	return fmt.Sprintf("config has kind %q, expected %q", e.Got, e.Expected)
}

// Document is a parsed, validated configuration of either kind "node" or "relay".
type Document struct {
	Kind  Kind
	Node  *NodeConfig
	Relay *RelayConfig
}

// IdentityDir returns the resolved persistent identity directory for the document.
func (d Document) IdentityDir() string {
	switch d.Kind {
	case KindNode:
		if d.Node != nil {
			return d.Node.Identity
		}
	case KindRelay:
		if d.Relay != nil {
			return d.Relay.Identity
		}
	}
	return ""
}

// NodeConfig is the declarative per-instance Syncthing node configuration (`kind: node`).
type NodeConfig struct {
	Kind       Kind                    `yaml:"kind"`
	Name       string                  `yaml:"name"`
	Identity   string                  `yaml:"identity"`
	DataDir    string                  `yaml:"data_dir"`
	RuntimeDir string                  `yaml:"runtime_dir"`
	Binary     string                  `yaml:"binary"`
	Control    *ControlConfig          `yaml:"control"`
	Transport  TransportConfig         `yaml:"transport"`
	Peers      map[string]PeerConfig   `yaml:"peers"`
	Folders    map[string]FolderConfig `yaml:"folders"`
}

// ControlConfig configures Syncthing's local Unix-socket control API.
// Omitting control (or setting enabled: false) disables Syncthing's HTTP/GUI stack.
// When enabled with socket omitted/null, an OS-native default socket path is used.
type ControlConfig struct {
	Enabled *bool  `yaml:"enabled"`
	Socket  string `yaml:"socket"`
}

// IsEnabled reports whether the local control socket is enabled.
func (c *ControlConfig) IsEnabled() bool {
	if c == nil {
		return false
	}
	if c.Enabled != nil {
		return *c.Enabled
	}
	return true
}

// ControlSocketPath returns the resolved control Unix socket path, or "" when control is disabled.
func (cfg NodeConfig) ControlSocketPath() string {
	if !cfg.Control.IsEnabled() {
		return ""
	}
	return cfg.Control.Socket
}

// TransportConfig controls local listeners, private relays, and bandwidth limits.
type TransportConfig struct {
	Listen         []string               `yaml:"listen"`
	LocalDiscovery bool                   `yaml:"local_discovery"`
	Relays         map[string]RelayTarget `yaml:"relays"`
	Limits         BandwidthLimits        `yaml:"limits"`
}

// RelayTarget defines a single private strelaysrv endpoint.
type RelayTarget struct {
	Address   string `yaml:"address"`
	ID        string `yaml:"id"`
	TokenFile string `yaml:"token_file"`
}

// BandwidthLimits specifies optional global send/receive caps (e.g. "20MB/s").
// When send or recv is set, limits also apply to LAN/private-subnet peers unless
// lan is explicitly set to false.
type BandwidthLimits struct {
	Send string `yaml:"send"`
	Recv string `yaml:"recv"`
	LAN  *bool  `yaml:"lan"`
}

// PeerConfig defines a remote Syncthing node.
type PeerConfig struct {
	ID          string   `yaml:"id"`
	Endpoints   []string `yaml:"endpoints"`
	Relays      []string `yaml:"relays"`
	Untrusted   bool     `yaml:"untrusted"`
	Paused      bool     `yaml:"paused"`
	Compression string   `yaml:"compression"`
}

// FolderConfig defines a synchronized folder.
type FolderConfig struct {
	Path           string                  `yaml:"path"`
	Label          string                  `yaml:"label"`
	Mode           string                  `yaml:"mode"`
	Peers          []FolderPeerRef         `yaml:"peers"`
	Ignore         []string                `yaml:"ignore"`
	Conflicts      *int                    `yaml:"conflicts"`
	Preserve       FolderPreserveConfig    `yaml:"preserve"`
	Versioning     *FolderVersioningConfig `yaml:"versioning"`
	RescanInterval *Duration               `yaml:"rescan_interval"`
	FSWatcher      *bool                   `yaml:"fs_watcher"`
	MinDiskFree    string                  `yaml:"min_disk_free"`
	Paused         bool                    `yaml:"paused"`
}

// FolderVersioningConfig configures Syncthing file versioning on sync or receive folders.
type FolderVersioningConfig struct {
	Type            string    `yaml:"type"`
	Keep            *int      `yaml:"keep"`
	CleanoutDays    *int      `yaml:"cleanout_days"`
	MaxAgeDays      *int      `yaml:"max_age_days"`
	CleanupInterval *Duration `yaml:"cleanup_interval"`
	Path            string    `yaml:"path"`
}

// FolderPreserveConfig controls metadata preservation semantics for a folder.
type FolderPreserveConfig struct {
	Permissions *bool `yaml:"permissions"`
	Ownership   bool  `yaml:"ownership"`
	Xattrs      bool  `yaml:"xattrs"`
}

// FolderPeerRef accepts either a peer name string ("nas") or a structured
// mapping ({peer: "vps-hub", password_file: "/etc/syncd/notes.pass"}).
type FolderPeerRef struct {
	Peer         string
	PasswordFile string
}

// UnmarshalYAML decodes either a scalar peer name or a strict mapping.
func (ref *FolderPeerRef) UnmarshalYAML(node *yaml.Node) error {
	node = derefAlias(node)
	switch node.Kind {
	case yaml.ScalarNode:
		if node.ShortTag() != "!!str" {
			return fmt.Errorf("folder peer entry must be a string or mapping (got %s)", node.ShortTag())
		}
		ref.Peer = strings.TrimSpace(node.Value)
		if ref.Peer == "" {
			return errors.New("folder peer name must not be empty")
		}
		return nil
	case yaml.MappingNode:
		var seenPeer, seenPassword bool
		for i := 0; i+1 < len(node.Content); i += 2 {
			keyNode := derefAlias(node.Content[i])
			valNode := derefAlias(node.Content[i+1])
			if keyNode.Kind != yaml.ScalarNode {
				return errors.New("folder peer mapping key must be a string")
			}
			switch keyNode.Value {
			case "peer":
				if seenPeer {
					return errors.New("duplicate key \"peer\" in folder peer entry")
				}
				if valNode.Kind != yaml.ScalarNode || valNode.ShortTag() != "!!str" {
					return errors.New("folder peer \"peer\" must be a string")
				}
				ref.Peer = strings.TrimSpace(valNode.Value)
				seenPeer = true
			case "password_file":
				if seenPassword {
					return errors.New("duplicate key \"password_file\" in folder peer entry")
				}
				if valNode.Kind == yaml.ScalarNode && valNode.ShortTag() == "!!null" {
					ref.PasswordFile = ""
					seenPassword = true
					continue
				}
				if valNode.Kind != yaml.ScalarNode || valNode.ShortTag() != "!!str" {
					return errors.New("folder peer \"password_file\" must be a string")
				}
				ref.PasswordFile = strings.TrimSpace(valNode.Value)
				seenPassword = true
			default:
				return fmt.Errorf("unknown field %q in folder peer entry", keyNode.Value)
			}
		}
		if ref.Peer == "" {
			return errors.New("folder peer mapping requires non-empty \"peer\" field")
		}
		return nil
	default:
		return fmt.Errorf("folder peer entry must be a string or mapping")
	}
}

func derefAlias(node *yaml.Node) *yaml.Node {
	var seen map[*yaml.Node]struct{}
	for node != nil && node.Kind == yaml.AliasNode && node.Alias != nil {
		if seen == nil {
			seen = make(map[*yaml.Node]struct{}, 4)
		}
		if _, dup := seen[node]; dup {
			break
		}
		seen[node] = struct{}{}
		node = node.Alias
	}
	return node
}

// RelayConfig configures a private strelaysrv instance (`kind: relay`).
type RelayConfig struct {
	Kind           Kind                 `yaml:"kind"`
	Identity       string               `yaml:"identity"`
	Binary         string               `yaml:"binary"`
	Listen         string               `yaml:"listen"`
	ExtAddress     string               `yaml:"ext_address"`
	Protocol       string               `yaml:"protocol"`
	TokenFile      string               `yaml:"token_file"`
	Limits         RelayBandwidthLimits `yaml:"limits"`
	NetworkTimeout *Duration            `yaml:"network_timeout"`
	PingInterval   *Duration            `yaml:"ping_interval"`
	MessageTimeout *Duration            `yaml:"message_timeout"`
	Debug          bool                 `yaml:"debug"`
}

// RelayBandwidthLimits specifies optional per-session and global caps (e.g. "10MB/s").
type RelayBandwidthLimits struct {
	PerSession string `yaml:"per_session"`
	Global     string `yaml:"global"`
}

// Duration is a YAML-decodable Go time.Duration supporting duration strings and "0".
type Duration time.Duration

// UnmarshalYAML parses a Go duration string (e.g. "1h", "30s", "0").
func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	node = derefAlias(node)
	if node.Kind != yaml.ScalarNode {
		return errors.New("duration must be a scalar string")
	}
	raw := strings.TrimSpace(node.Value)
	if raw == "" {
		return errors.New("duration must not be empty")
	}
	if raw == "0" {
		*d = 0
		return nil
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", raw, err)
	}
	if parsed < 0 {
		return fmt.Errorf("duration %q must not be negative", raw)
	}
	*d = Duration(parsed)
	return nil
}

// Std returns the standard library time.Duration value.
func (d Duration) Std() time.Duration {
	return time.Duration(d)
}

// DiskSize represents Syncthing's <minDiskFree unit="...">value</minDiskFree>.
type DiskSize struct {
	Value float64
	Unit  string
}

// Secrets holds loaded secret material resolved from file paths referenced in NodeConfig.
type Secrets struct {
	RelayTokens     map[string]string            // relay name -> token
	FolderPasswords map[string]map[string]string // folder ID -> peer name -> password
}

// Load reads, strictly decodes, normalizes defaults, and validates a discriminated YAML config.
func Load(path string) (Document, error) {
	return LoadExpected(path, "")
}

// LoadExpected reads and parses a YAML config, failing fast with KindMismatchError when
// expected is non-empty and differs from the document's declared kind.
func LoadExpected(path string, expected Kind) (Document, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Document{}, fmt.Errorf("read config %q: %w", path, err)
	}
	doc, err := ParseExpected(raw, expected)
	if err != nil {
		if mismatch, ok := errors.AsType[*KindMismatchError](err); ok {
			mismatch.Path = path
		}
		return Document{}, err
	}
	return doc, nil
}

// Parse strictly decodes, normalizes defaults, expands home paths, and validates discriminated YAML bytes.
func Parse(raw []byte) (Document, error) {
	return ParseExpected(raw, "")
}

// ParseExpected parses discriminated YAML bytes and enforces expected kind when non-empty.
func ParseExpected(raw []byte, expected Kind) (Document, error) {
	if expected != "" {
		normalizedExpected, err := ParseKind(string(expected))
		if err != nil {
			return Document{}, err
		}
		expected = normalizedExpected
	}

	kind, err := extractDocumentKind(raw)
	if err != nil {
		return Document{}, err
	}
	if expected != "" && kind != expected {
		return Document{}, &KindMismatchError{Got: kind, Expected: expected}
	}

	switch kind {
	case KindNode:
		var cfg NodeConfig
		if err := decodeStrictYAML(raw, &cfg); err != nil {
			return Document{}, err
		}
		applyNodeDefaults(&cfg)
		if err := expandNodePaths(&cfg); err != nil {
			return Document{}, err
		}
		if err := populateDefaultNodeStateDirs(&cfg); err != nil {
			return Document{}, err
		}
		if err := cfg.Validate(); err != nil {
			return Document{}, err
		}
		cleanNodeDirectoryPaths(&cfg)
		return Document{Kind: KindNode, Node: &cfg}, nil

	case KindRelay:
		var cfg RelayConfig
		if err := decodeStrictYAML(raw, &cfg); err != nil {
			return Document{}, err
		}
		applyRelayDefaults(&cfg)
		if err := expandRelayPaths(&cfg); err != nil {
			return Document{}, err
		}
		if err := populateDefaultRelayIdentityDir(&cfg); err != nil {
			return Document{}, err
		}
		if err := cfg.Validate(); err != nil {
			return Document{}, err
		}
		cfg.Identity = filepath.Clean(cfg.Identity)
		return Document{Kind: KindRelay, Relay: &cfg}, nil

	default:
		return Document{}, fmt.Errorf("unsupported kind %q (must be %q or %q)", kind, KindNode, KindRelay)
	}
}

// LoadNode reads and validates a `kind: node` YAML configuration.
func LoadNode(path string) (NodeConfig, error) {
	doc, err := LoadExpected(path, KindNode)
	if err != nil {
		return NodeConfig{}, err
	}
	return *doc.Node, nil
}

// ParseNode strictly decodes and validates `kind: node` YAML bytes.
func ParseNode(raw []byte) (NodeConfig, error) {
	doc, err := ParseExpected(raw, KindNode)
	if err != nil {
		return NodeConfig{}, err
	}
	return *doc.Node, nil
}

// LoadRelay reads and validates a `kind: relay` YAML configuration.
func LoadRelay(path string) (RelayConfig, error) {
	doc, err := LoadExpected(path, KindRelay)
	if err != nil {
		return RelayConfig{}, err
	}
	return *doc.Relay, nil
}

// ParseRelay strictly decodes and validates `kind: relay` YAML bytes.
func ParseRelay(raw []byte) (RelayConfig, error) {
	doc, err := ParseExpected(raw, KindRelay)
	if err != nil {
		return RelayConfig{}, err
	}
	return *doc.Relay, nil
}

func extractDocumentKind(raw []byte) (Kind, error) {
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return "", errors.New("configuration file is empty")
		}
		return "", fmt.Errorf("decode YAML: %w", err)
	}
	var trailing yaml.Node
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return "", errors.New("configuration must contain a single YAML document")
		}
		return "", fmt.Errorf("unexpected trailing YAML content: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return "", errors.New("configuration file is empty")
	}

	root := derefAlias(doc.Content[0])
	if root.Kind == yaml.ScalarNode && root.ShortTag() == "!!null" {
		return "", errors.New("configuration file is empty")
	}
	if root.Kind != yaml.MappingNode {
		return "", errors.New("configuration must be a YAML mapping")
	}

	valNode, found, err := lookupMappingKind(root, make(map[*yaml.Node]struct{}))
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("kind is required (must be %q or %q)", KindNode, KindRelay)
	}
	valNode = derefAlias(valNode)
	if valNode.Kind == yaml.ScalarNode && valNode.ShortTag() == "!!null" {
		return "", fmt.Errorf("kind is required (must be %q or %q)", KindNode, KindRelay)
	}
	if valNode.Kind != yaml.ScalarNode || valNode.ShortTag() != "!!str" {
		return "", fmt.Errorf("kind must be a string (%q or %q)", KindNode, KindRelay)
	}
	return ParseKind(valNode.Value)
}

func isYAMLMergeKey(node *yaml.Node) bool {
	return node != nil &&
		node.Kind == yaml.ScalarNode &&
		node.Value == "<<" &&
		(node.Tag == "" || node.Tag == "!" || node.ShortTag() == "!!merge")
}

func lookupMappingKind(mapping *yaml.Node, visited map[*yaml.Node]struct{}) (*yaml.Node, bool, error) {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil, false, nil
	}
	if _, seen := visited[mapping]; seen {
		return nil, false, errors.New("decode YAML: cyclic merge key in configuration")
	}
	visited[mapping] = struct{}{}
	defer delete(visited, mapping)

	var (
		directVal   *yaml.Node
		foundDirect bool
		mergeVal    *yaml.Node
		foundMerge  bool
	)
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		rawKey := mapping.Content[i]
		if isYAMLMergeKey(rawKey) {
			if foundMerge {
				return nil, false, errors.New("decode YAML: duplicate merge key \"<<\" in configuration")
			}
			foundMerge = true
			mergeVal = mapping.Content[i+1]
			continue
		}
		keyNode := derefAlias(rawKey)
		if keyNode.Kind != yaml.ScalarNode || keyNode.ShortTag() != "!!str" || keyNode.Value != "kind" {
			continue
		}
		if foundDirect {
			return nil, false, errors.New("duplicate key \"kind\" in configuration")
		}
		foundDirect = true
		directVal = derefAlias(mapping.Content[i+1])
	}
	if foundDirect {
		return directVal, true, nil
	}
	if !foundMerge {
		return nil, false, nil
	}

	switch mergeVal.Kind {
	case yaml.MappingNode:
		return lookupMappingKind(mergeVal, visited)
	case yaml.AliasNode:
		target := derefAlias(mergeVal)
		if target.Kind != yaml.MappingNode {
			return nil, false, errors.New("decode YAML: map merge requires map or sequence of maps as the value")
		}
		return lookupMappingKind(target, visited)
	case yaml.SequenceNode:
		var (
			foundVal *yaml.Node
			found    bool
		)
		for _, elem := range mergeVal.Content {
			if elem.Kind == yaml.AliasNode {
				elem = derefAlias(elem)
			}
			if elem.Kind != yaml.MappingNode {
				return nil, false, errors.New("decode YAML: map merge requires map or sequence of maps as the value")
			}
			val, ok, err := lookupMappingKind(elem, visited)
			if err != nil {
				return nil, false, err
			}
			if !found && ok {
				foundVal = val
				found = true
			}
		}
		return foundVal, found, nil
	default:
		return nil, false, errors.New("decode YAML: map merge requires map or sequence of maps as the value")
	}
}

func decodeStrictYAML(raw []byte, dst any) error {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("configuration file is empty")
		}
		return fmt.Errorf("decode YAML: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("configuration must contain a single YAML document")
		}
		return fmt.Errorf("unexpected trailing YAML content: %w", err)
	}
	return nil
}

func applyNodeDefaults(cfg *NodeConfig) {
	cfg.Kind = Kind(strings.TrimSpace(string(cfg.Kind)))
	cfg.Name = strings.TrimSpace(cfg.Name)
	cfg.Identity = strings.TrimSpace(cfg.Identity)
	cfg.DataDir = strings.TrimSpace(cfg.DataDir)
	cfg.RuntimeDir = strings.TrimSpace(cfg.RuntimeDir)
	if cfg.Control != nil {
		cfg.Control.Socket = strings.TrimSpace(cfg.Control.Socket)
	}
	cfg.Binary = strings.TrimSpace(cfg.Binary)
	if cfg.Binary == "" {
		cfg.Binary = DefaultSyncthingBin
	}

	for i, addr := range cfg.Transport.Listen {
		cfg.Transport.Listen[i] = strings.TrimSpace(addr)
	}
	cfg.Transport.Limits.Send = strings.TrimSpace(cfg.Transport.Limits.Send)
	cfg.Transport.Limits.Recv = strings.TrimSpace(cfg.Transport.Limits.Recv)
	for name, relay := range cfg.Transport.Relays {
		relay.Address = strings.TrimSpace(relay.Address)
		relay.ID = strings.TrimSpace(relay.ID)
		relay.TokenFile = strings.TrimSpace(relay.TokenFile)
		cfg.Transport.Relays[name] = relay
	}

	for name, peer := range cfg.Peers {
		peer.ID = strings.TrimSpace(peer.ID)
		for i, ep := range peer.Endpoints {
			peer.Endpoints[i] = strings.TrimSpace(ep)
		}
		for i, r := range peer.Relays {
			peer.Relays[i] = strings.TrimSpace(r)
		}
		peer.Compression = strings.TrimSpace(peer.Compression)
		if peer.Compression == "" {
			peer.Compression = DefaultCompression
		}
		cfg.Peers[name] = peer
	}

	for id, folder := range cfg.Folders {
		folder.Path = strings.TrimSpace(folder.Path)
		folder.Label = strings.TrimSpace(folder.Label)
		folder.Mode = strings.TrimSpace(folder.Mode)
		folder.MinDiskFree = strings.TrimSpace(folder.MinDiskFree)
		if folder.Mode == "" {
			folder.Mode = FolderModeSync
		}
		if folder.Label == "" {
			folder.Label = id
		}
		if folder.MinDiskFree == "" {
			folder.MinDiskFree = DefaultMinDiskFreeSpec
		}
		if folder.Versioning != nil {
			folder.Versioning.Type = strings.TrimSpace(folder.Versioning.Type)
			folder.Versioning.Path = strings.TrimSpace(folder.Versioning.Path)
		}
		cfg.Folders[id] = folder
	}
}

func applyRelayDefaults(cfg *RelayConfig) {
	cfg.Kind = Kind(strings.TrimSpace(string(cfg.Kind)))
	cfg.Identity = strings.TrimSpace(cfg.Identity)
	cfg.Binary = strings.TrimSpace(cfg.Binary)
	cfg.Listen = strings.TrimSpace(cfg.Listen)
	cfg.ExtAddress = strings.TrimSpace(cfg.ExtAddress)
	cfg.Protocol = strings.TrimSpace(cfg.Protocol)
	cfg.TokenFile = strings.TrimSpace(cfg.TokenFile)
	cfg.Limits.PerSession = strings.TrimSpace(cfg.Limits.PerSession)
	cfg.Limits.Global = strings.TrimSpace(cfg.Limits.Global)

	if cfg.Listen == "" {
		cfg.Listen = DefaultRelayListen
	}
	if cfg.Protocol == "" {
		cfg.Protocol = DefaultRelayProtocol
	}
	if cfg.Binary == "" {
		cfg.Binary = DefaultStrelaysrvBin
	}
}

// ExpandHomePath expands a leading "~" or "~/" path prefix using os.UserHomeDir.
// Paths not starting with "~" are returned unchanged without inspecting the environment.
// Named-user tilde prefixes ("~other/...") are rejected explicitly.
func ExpandHomePath(raw string) (string, error) {
	if raw == "" || raw[0] != '~' {
		return raw, nil
	}
	if len(raw) > 1 && raw[1] != '/' && raw[1] != filepath.Separator {
		return "", fmt.Errorf("tilde expansion for another user (%q) is not supported; use an explicit path", raw)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("expand %q: cannot determine home directory: %w", raw, err)
	}
	if strings.TrimSpace(home) == "" {
		return "", fmt.Errorf("expand %q: cannot determine home directory: HOME is empty", raw)
	}
	cleanedHome := filepath.Clean(home)
	if raw == "~" {
		return cleanedHome, nil
	}
	trimmedHome := strings.TrimRight(cleanedHome, string(filepath.Separator))
	if filepath.Separator != '/' {
		trimmedHome = strings.TrimRight(trimmedHome, "/")
	}
	return trimmedHome + filepath.FromSlash(raw[1:]), nil
}

func expandNodePaths(cfg *NodeConfig) error {
	var err error
	if cfg.Identity, err = expandFieldPath("identity", cfg.Identity); err != nil {
		return err
	}
	if cfg.DataDir, err = expandFieldPath("data_dir", cfg.DataDir); err != nil {
		return err
	}
	if cfg.RuntimeDir, err = expandFieldPath("runtime_dir", cfg.RuntimeDir); err != nil {
		return err
	}
	if cfg.Control != nil {
		if cfg.Control.Socket, err = expandFieldPath("control.socket", cfg.Control.Socket); err != nil {
			return err
		}
	}
	if cfg.Binary, err = expandFieldPath("binary", cfg.Binary); err != nil {
		return err
	}
	for _, name := range sortedKeys(cfg.Transport.Relays) {
		relay := cfg.Transport.Relays[name]
		if relay.TokenFile, err = expandFieldPath(fmt.Sprintf("transport.relays.%s.token_file", name), relay.TokenFile); err != nil {
			return err
		}
		cfg.Transport.Relays[name] = relay
	}
	for _, id := range sortedKeys(cfg.Folders) {
		folder := cfg.Folders[id]
		if folder.Path, err = expandFieldPath(fmt.Sprintf("folders.%s.path", id), folder.Path); err != nil {
			return err
		}
		for i := range folder.Peers {
			field := fmt.Sprintf("folders.%s.peers.%s.password_file", id, folder.Peers[i].Peer)
			if folder.Peers[i].PasswordFile, err = expandFieldPath(field, folder.Peers[i].PasswordFile); err != nil {
				return err
			}
		}
		if folder.Versioning != nil {
			if folder.Versioning.Path, err = expandFieldPath(fmt.Sprintf("folders.%s.versioning.path", id), folder.Versioning.Path); err != nil {
				return err
			}
		}
		cfg.Folders[id] = folder
	}
	return nil
}

func expandRelayPaths(cfg *RelayConfig) error {
	var err error
	if cfg.Identity, err = expandFieldPath("identity", cfg.Identity); err != nil {
		return err
	}
	if cfg.TokenFile, err = expandFieldPath("token_file", cfg.TokenFile); err != nil {
		return err
	}
	if cfg.Binary, err = expandFieldPath("binary", cfg.Binary); err != nil {
		return err
	}
	return nil
}

func expandFieldPath(field, raw string) (string, error) {
	expanded, err := ExpandHomePath(raw)
	if err != nil {
		return "", fmt.Errorf("%s: %w", field, err)
	}
	return expanded, nil
}

func cleanNodeDirectoryPaths(cfg *NodeConfig) {
	cfg.Identity = filepath.Clean(cfg.Identity)
	cfg.DataDir = filepath.Clean(cfg.DataDir)
	if cfg.RuntimeDir != "" {
		cfg.RuntimeDir = filepath.Clean(cfg.RuntimeDir)
	}
	for id, folder := range cfg.Folders {
		folder.Path = filepath.Clean(folder.Path)
		if folder.Versioning != nil && folder.Versioning.Path != "" {
			folder.Versioning.Path = filepath.Clean(folder.Versioning.Path)
		}
		cfg.Folders[id] = folder
	}
}

// DefaultIdentityDir returns the default persistent identity directory for a node.
func DefaultIdentityDir() (string, error) {
	base, err := defaultNodeStateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "identity"), nil
}

// DefaultDataDir returns the default persistent Syncthing data directory for a node.
func DefaultDataDir() (string, error) {
	base, err := defaultNodeStateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "data"), nil
}

// DefaultRelayIdentityDir returns the default persistent identity directory for a private relay.
func DefaultRelayIdentityDir() (string, error) {
	userCfgDir, _ := os.UserConfigDir()
	homeDir, _ := os.UserHomeDir()
	return resolveRelayIdentityDir(
		os.Getenv("STATE_DIRECTORY"),
		os.Getenv("XDG_DATA_HOME"),
		userCfgDir,
		homeDir,
		runtime.GOOS,
		os.Geteuid() == 0,
	)
}

func defaultNodeStateDir() (string, error) {
	userCfgDir, _ := os.UserConfigDir()
	homeDir, _ := os.UserHomeDir()
	return resolveNodeStateDir(
		os.Getenv("STATE_DIRECTORY"),
		os.Getenv("XDG_DATA_HOME"),
		userCfgDir,
		homeDir,
		runtime.GOOS,
		os.Geteuid() == 0,
	)
}

// DefaultControlSocketPath resolves the OS-native control socket path used when
// control is enabled with socket omitted/null. It intentionally ignores $RUNTIME_DIRECTORY
// so daemon and out-of-band CLI invocations agree on the same IPC rendezvous path.
func DefaultControlSocketPath() (string, error) {
	cacheDir, _ := os.UserCacheDir()
	return resolveDefaultControlSocket(
		os.Getenv("XDG_RUNTIME_DIR"),
		cacheDir,
		runtime.GOOS,
		os.Geteuid() == 0,
	)
}

func resolveDefaultControlSocket(xdgRuntimeDir, userCacheDir, goos string, isRoot bool) (string, error) {
	if goos == "linux" && isRoot {
		return filepath.Join("/run", AppName, "api.sock"), nil
	}
	if trimmed := strings.TrimSpace(xdgRuntimeDir); trimmed != "" && filepath.IsAbs(trimmed) {
		return filepath.Join(filepath.Clean(trimmed), AppName, "api.sock"), nil
	}
	if trimmed := strings.TrimSpace(userCacheDir); trimmed != "" && filepath.IsAbs(trimmed) {
		return filepath.Join(filepath.Clean(trimmed), AppName, "api.sock"), nil
	}
	return "", errors.New("cannot determine default control.socket path; set an explicit absolute path")
}

func populateDefaultNodeStateDirs(cfg *NodeConfig) error {
	if cfg.Identity == "" {
		dir, err := DefaultIdentityDir()
		if err != nil {
			return fmt.Errorf("identity: %w", err)
		}
		cfg.Identity = dir
	}
	if cfg.DataDir == "" {
		dir, err := DefaultDataDir()
		if err != nil {
			return fmt.Errorf("data_dir: %w", err)
		}
		cfg.DataDir = dir
	}
	if cfg.Control.IsEnabled() && cfg.Control.Socket == "" {
		sock, err := DefaultControlSocketPath()
		if err != nil {
			return fmt.Errorf("control.socket: %w", err)
		}
		cfg.Control.Socket = sock
	}
	return nil
}

func populateDefaultRelayIdentityDir(cfg *RelayConfig) error {
	if cfg.Identity == "" {
		dir, err := DefaultRelayIdentityDir()
		if err != nil {
			return fmt.Errorf("identity: %w", err)
		}
		cfg.Identity = dir
	}
	return nil
}

func resolveNodeStateDir(systemdStateDir, xdgDataHome, userConfigDir, homeDir, goos string, isRoot bool) (string, error) {
	for _, entry := range filepath.SplitList(systemdStateDir) {
		if trimmed := strings.TrimSpace(entry); trimmed != "" && filepath.IsAbs(trimmed) {
			return filepath.Clean(trimmed), nil
		}
	}
	if goos == "linux" && isRoot {
		return filepath.Join("/var/lib", AppName), nil
	}
	if goos == "darwin" {
		if trimmed := strings.TrimSpace(userConfigDir); trimmed != "" && filepath.IsAbs(trimmed) {
			return filepath.Join(filepath.Clean(trimmed), AppName), nil
		}
	}
	if trimmed := strings.TrimSpace(xdgDataHome); trimmed != "" && filepath.IsAbs(trimmed) {
		return filepath.Join(filepath.Clean(trimmed), AppName), nil
	}
	if trimmed := strings.TrimSpace(homeDir); trimmed != "" && filepath.IsAbs(trimmed) {
		return filepath.Join(filepath.Clean(trimmed), ".local", "share", AppName), nil
	}
	return "", errors.New("cannot determine default state directory; set path explicitly or configure HOME")
}

func resolveRelayIdentityDir(systemdStateDir, xdgDataHome, userConfigDir, homeDir, goos string, isRoot bool) (string, error) {
	for _, entry := range filepath.SplitList(systemdStateDir) {
		if trimmed := strings.TrimSpace(entry); trimmed != "" && filepath.IsAbs(trimmed) {
			return filepath.Join(filepath.Clean(trimmed), "identity"), nil
		}
	}
	if goos == "linux" && isRoot {
		return filepath.Join("/var/lib", AppName+"-relay", "identity"), nil
	}
	base, err := resolveNodeStateDir("", xdgDataHome, userConfigDir, homeDir, goos, isRoot)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "relay-identity"), nil
}

// Validate checks all structural, addressing, reference, and security invariants of NodeConfig.
func (cfg NodeConfig) Validate() error {
	if cfg.Kind != KindNode {
		if cfg.Kind == "" {
			return fmt.Errorf("kind is required (must be %q)", KindNode)
		}
		return &KindMismatchError{Got: cfg.Kind, Expected: KindNode}
	}
	if strings.ContainsRune(cfg.Binary, 0) {
		return errors.New("binary must not contain NUL bytes")
	}
	if err := validateNonRootAbsPath("identity", cfg.Identity); err != nil {
		return err
	}
	if err := validateNonRootAbsPath("data_dir", cfg.DataDir); err != nil {
		return err
	}
	cleanIdentity := filepath.Clean(cfg.Identity)
	cleanDataDir := filepath.Clean(cfg.DataDir)
	if PathsOverlap(cleanIdentity, cleanDataDir) {
		return fmt.Errorf("identity %q and data_dir %q must be distinct directories and must not overlap", cfg.Identity, cfg.DataDir)
	}
	var cleanSocket string
	if cfg.Control != nil {
		if !cfg.Control.IsEnabled() {
			if cfg.Control.Socket != "" {
				return errors.New("control.socket must not be set when control.enabled is false")
			}
		} else {
			sock := cfg.Control.Socket
			if err := validateAbsPath("control.socket", sock); err != nil {
				return err
			}
			cleanSocket = filepath.Clean(sock)
			if strings.HasSuffix(sock, "/") || strings.HasSuffix(sock, "/.") || strings.HasSuffix(sock, "/..") || isFilesystemRoot(cleanSocket) {
				return fmt.Errorf("control.socket %q must be a socket file path, not a directory", sock)
			}
			if maxLen := maxUnixSocketPathLen(runtime.GOOS); maxLen > 0 && len(sock) > maxLen {
				return fmt.Errorf("control.socket %q exceeds %s Unix socket path limit (%d bytes > %d); use a shorter path", sock, runtime.GOOS, len(sock), maxLen)
			}
			if PathsOverlap(cleanSocket, cleanIdentity) {
				return fmt.Errorf("control.socket %q must not overlap identity directory %q", sock, cfg.Identity)
			}
			if PathsOverlap(cleanSocket, cleanDataDir) {
				return fmt.Errorf("control.socket %q must not overlap data_dir %q", sock, cfg.DataDir)
			}
			cleanAPIKey := APIKeyPath(cleanSocket)
			if PathsOverlap(cleanAPIKey, cleanIdentity) {
				return fmt.Errorf("control API key path %q (derived from control.socket %q) must not overlap identity directory %q", cleanAPIKey, sock, cfg.Identity)
			}
			if PathsOverlap(cleanAPIKey, cleanDataDir) {
				return fmt.Errorf("control API key path %q (derived from control.socket %q) must not overlap data_dir %q", cleanAPIKey, sock, cfg.DataDir)
			}
		}
	}

	if err := cfg.validateTransport(); err != nil {
		return err
	}
	if err := cfg.validatePeers(); err != nil {
		return err
	}
	if err := cfg.validateFolders(cleanSocket); err != nil {
		return err
	}
	if cfg.RuntimeDir != "" {
		if err := cfg.ValidateRuntimeDir(cfg.RuntimeDir); err != nil {
			return err
		}
	}
	return nil
}

// ValidateRuntimeDir verifies that a resolved ephemeral runtime directory is an
// absolute non-root path that does not lexically overlap identity, data_dir,
// synced folders, or folder versioning paths, and does not equal or nest inside
// control.socket. Checks are lexical and do not follow filesystem symlinks.
func (cfg NodeConfig) ValidateRuntimeDir(runtimeDir string) error {
	if err := validateNonRootAbsPath("runtime_dir", runtimeDir); err != nil {
		return err
	}
	cleanRuntime := filepath.Clean(runtimeDir)
	if cfg.Identity != "" {
		cleanIdentity := filepath.Clean(cfg.Identity)
		if PathsOverlap(cleanRuntime, cleanIdentity) {
			return fmt.Errorf("runtime_dir %q must not overlap identity directory %q", runtimeDir, cfg.Identity)
		}
	}
	if cfg.DataDir != "" {
		cleanDataDir := filepath.Clean(cfg.DataDir)
		if PathsOverlap(cleanRuntime, cleanDataDir) {
			return fmt.Errorf("runtime_dir %q must not overlap data_dir %q", runtimeDir, cfg.DataDir)
		}
	}
	if sock := cfg.ControlSocketPath(); sock != "" {
		cleanSock := filepath.Clean(sock)
		if pathContains(cleanSock, cleanRuntime) {
			return fmt.Errorf("control.socket %q must not equal or contain runtime_dir %q", sock, runtimeDir)
		}
		cleanAPIKey := APIKeyPath(cleanSock)
		if pathContains(cleanAPIKey, cleanRuntime) {
			return fmt.Errorf("control API key path %q (derived from control.socket %q) must not equal or contain runtime_dir %q", cleanAPIKey, sock, runtimeDir)
		}
	}
	for _, id := range sortedKeys(cfg.Folders) {
		folder := cfg.Folders[id]
		if folder.Path != "" {
			cleanFolder := filepath.Clean(folder.Path)
			if PathsOverlap(cleanRuntime, cleanFolder) {
				return fmt.Errorf("runtime_dir %q must not overlap folders.%s.path %q", runtimeDir, id, cleanFolder)
			}
		}
		if folder.Versioning != nil && folder.Versioning.Path != "" {
			cleanVer := filepath.Clean(folder.Versioning.Path)
			if PathsOverlap(cleanRuntime, cleanVer) {
				return fmt.Errorf("runtime_dir %q must not overlap folders.%s.versioning.path %q", runtimeDir, id, cleanVer)
			}
		}
	}
	return nil
}

func (cfg NodeConfig) validateTransport() error {
	seenListen := make(map[string]struct{}, len(cfg.Transport.Listen))
	for _, rawAddr := range cfg.Transport.Listen {
		addr := strings.TrimSpace(rawAddr)
		if err := validateDirectTransportURL(addr, true); err != nil {
			return fmt.Errorf("transport.listen %q: %w", rawAddr, err)
		}
		if _, dup := seenListen[addr]; dup {
			return fmt.Errorf("transport.listen contains duplicate address %q", addr)
		}
		seenListen[addr] = struct{}{}
	}

	for _, name := range sortedKeys(cfg.Transport.Relays) {
		relay := cfg.Transport.Relays[name]
		if strings.TrimSpace(name) == "" {
			return errors.New("transport.relays key must not be empty")
		}
		if err := validateHostPort(relay.Address, false); err != nil {
			return fmt.Errorf("transport.relays.%s.address %q: %w", name, relay.Address, err)
		}
		if _, err := identity.ParseDeviceID(relay.ID); err != nil {
			return fmt.Errorf("transport.relays.%s.id: %w", name, err)
		}
		if relay.TokenFile != "" {
			if err := validateAbsPath(fmt.Sprintf("transport.relays.%s.token_file", name), relay.TokenFile); err != nil {
				return err
			}
		}
	}

	if cfg.Transport.Limits.Send != "" {
		if _, err := ParseRateKiBps(cfg.Transport.Limits.Send); err != nil {
			return fmt.Errorf("transport.limits.send: %w", err)
		}
	}
	if cfg.Transport.Limits.Recv != "" {
		if _, err := ParseRateKiBps(cfg.Transport.Limits.Recv); err != nil {
			return fmt.Errorf("transport.limits.recv: %w", err)
		}
	}
	return nil
}

func (cfg NodeConfig) validatePeers() error {
	seenDeviceIDs := make(map[identity.DeviceID]string, len(cfg.Peers))
	for _, name := range sortedKeys(cfg.Peers) {
		peer := cfg.Peers[name]
		if strings.TrimSpace(name) == "" {
			return errors.New("peers key must not be empty")
		}
		deviceID, err := identity.ParseDeviceID(peer.ID)
		if err != nil {
			return fmt.Errorf("peers.%s.id: %w", name, err)
		}
		if prev, dup := seenDeviceIDs[deviceID]; dup {
			return fmt.Errorf("peers.%s.id duplicates peers.%s (%s)", name, prev, deviceID)
		}
		seenDeviceIDs[deviceID] = name

		seenEndpoints := make(map[string]struct{}, len(peer.Endpoints))
		for _, rawEndpoint := range peer.Endpoints {
			endpoint := strings.TrimSpace(rawEndpoint)
			if err := validateDirectTransportURL(endpoint, false); err != nil {
				return fmt.Errorf("peers.%s.endpoints %q: %w", name, rawEndpoint, err)
			}
			if _, dup := seenEndpoints[endpoint]; dup {
				return fmt.Errorf("peers.%s.endpoints contains duplicate %q", name, endpoint)
			}
			seenEndpoints[endpoint] = struct{}{}
		}

		seenRelays := make(map[string]struct{}, len(peer.Relays))
		for _, relayName := range peer.Relays {
			if _, exists := cfg.Transport.Relays[relayName]; !exists {
				return fmt.Errorf("peers.%s.relays references unknown relay %q", name, relayName)
			}
			if _, dup := seenRelays[relayName]; dup {
				return fmt.Errorf("peers.%s.relays contains duplicate relay %q", name, relayName)
			}
			seenRelays[relayName] = struct{}{}
		}

		switch peer.Compression {
		case "metadata", "always", "never":
		default:
			return fmt.Errorf("peers.%s.compression %q must be one of metadata, always, never", name, peer.Compression)
		}
	}
	return nil
}

func (cfg NodeConfig) validateFolders(cleanSocket string) error {
	cleanIdentity := filepath.Clean(cfg.Identity)
	cleanDataDir := filepath.Clean(cfg.DataDir)
	var cleanAPIKey string
	if cleanSocket != "" {
		cleanAPIKey = APIKeyPath(cleanSocket)
	}
	type labeledPath struct {
		id   string
		path string
	}
	folderPaths := make([]labeledPath, 0, len(cfg.Folders))
	versionPaths := make([]labeledPath, 0)

	for _, id := range sortedKeys(cfg.Folders) {
		folder := cfg.Folders[id]
		if strings.TrimSpace(id) == "" {
			return errors.New("folders key must not be empty")
		}
		if err := validateNonRootAbsPath(fmt.Sprintf("folders.%s.path", id), folder.Path); err != nil {
			return err
		}
		cleanPath := filepath.Clean(folder.Path)
		for _, prev := range folderPaths {
			if cleanPath == prev.path {
				return fmt.Errorf("folders.%s.path %q duplicates folders.%s", id, cleanPath, prev.id)
			}
			if PathsOverlap(cleanPath, prev.path) {
				return fmt.Errorf("folders.%s.path %q must not overlap folders.%s.path %q", id, cleanPath, prev.id, prev.path)
			}
		}
		folderPaths = append(folderPaths, labeledPath{id: id, path: cleanPath})
		if PathsOverlap(cleanPath, cleanIdentity) || PathsOverlap(cleanPath, cleanDataDir) {
			return fmt.Errorf("folders.%s.path %q must not overlap identity, data_dir, or runtime_dir", id, cleanPath)
		}
		if cleanSocket != "" {
			if PathsOverlap(cleanSocket, cleanPath) {
				return fmt.Errorf("control.socket %q must not overlap folders.%s.path %q", cleanSocket, id, cleanPath)
			}
			if PathsOverlap(cleanAPIKey, cleanPath) {
				return fmt.Errorf("control API key path %q (derived from control.socket %q) must not overlap folders.%s.path %q", cleanAPIKey, cleanSocket, id, cleanPath)
			}
		}

		switch folder.Mode {
		case FolderModeSync, FolderModeSend, FolderModeReceive, FolderModeReceiveEncrypted:
		default:
			return fmt.Errorf("folders.%s.mode %q must be one of sync, send, receive, receive_encrypted", id, folder.Mode)
		}

		if folder.Mode == FolderModeReceiveEncrypted {
			if (folder.Preserve.Permissions != nil && *folder.Preserve.Permissions) || folder.Preserve.Ownership || folder.Preserve.Xattrs {
				return fmt.Errorf("folders.%s (receive_encrypted) does not support preserve options", id)
			}
			if len(folder.Ignore) > 0 {
				return fmt.Errorf("folders.%s (receive_encrypted) does not support ignore patterns", id)
			}
		}

		if folder.Conflicts != nil && *folder.Conflicts < -1 {
			return fmt.Errorf("folders.%s.conflicts must be >= -1 (got %d)", id, *folder.Conflicts)
		}

		if folder.RescanInterval != nil {
			d := folder.RescanInterval.Std()
			if d < 0 || (d > 0 && (d < time.Second || d%time.Second != 0)) {
				return fmt.Errorf("folders.%s.rescan_interval %q must be 0 or a whole number of seconds (>= 1s)", id, d)
			}
			if d > 365*24*time.Hour {
				return fmt.Errorf("folders.%s.rescan_interval exceeds 365d maximum", id)
			}
		}

		if _, err := ParseDiskSize(folder.MinDiskFree); err != nil {
			return fmt.Errorf("folders.%s.min_disk_free: %w", id, err)
		}

		if folder.Versioning != nil {
			cleanVerPath, err := validateFolderVersioning(id, folder, cleanPath, cleanIdentity, cleanDataDir, cleanSocket)
			if err != nil {
				return err
			}
			if cleanVerPath != "" {
				for _, prev := range versionPaths {
					if cleanVerPath == prev.path {
						return fmt.Errorf("folders.%s.versioning.path %q duplicates folders.%s.versioning.path", id, cleanVerPath, prev.id)
					}
					if PathsOverlap(cleanVerPath, prev.path) {
						return fmt.Errorf("folders.%s.versioning.path %q must not overlap folders.%s.versioning.path %q", id, cleanVerPath, prev.id, prev.path)
					}
				}
				versionPaths = append(versionPaths, labeledPath{id: id, path: cleanVerPath})
			}
		}

		for i, pat := range folder.Ignore {
			if strings.ContainsAny(pat, "\r\n") {
				return fmt.Errorf("folders.%s.ignore[%d] must be a single line without newlines", id, i)
			}
			trimmed := strings.TrimSpace(pat)
			if trimmed == "" {
				return fmt.Errorf("folders.%s.ignore[%d] must not be empty or whitespace-only", id, i)
			}
			if strings.HasPrefix(trimmed, "//") {
				return fmt.Errorf("folders.%s.ignore[%d] must not be a Syncthing comment (use YAML comments instead)", id, i)
			}
		}

		seenPeers := make(map[string]struct{}, len(folder.Peers))
		for _, peerRef := range folder.Peers {
			peer, exists := cfg.Peers[peerRef.Peer]
			if !exists {
				return fmt.Errorf("folders.%s.peers references unknown peer %q", id, peerRef.Peer)
			}
			if _, dup := seenPeers[peerRef.Peer]; dup {
				return fmt.Errorf("folders.%s.peers contains duplicate peer %q", id, peerRef.Peer)
			}
			seenPeers[peerRef.Peer] = struct{}{}

			if peerRef.PasswordFile != "" {
				if err := validateAbsPath(fmt.Sprintf("folders.%s.peers.%s.password_file", id, peerRef.Peer), peerRef.PasswordFile); err != nil {
					return err
				}
			}

			if folder.Mode == FolderModeReceiveEncrypted {
				if peerRef.PasswordFile != "" {
					return fmt.Errorf("folders.%s (receive_encrypted) must not set password_file for peer %q", id, peerRef.Peer)
				}
			} else if peer.Untrusted && peerRef.PasswordFile == "" {
				return fmt.Errorf("folders.%s shares with untrusted peer %q and requires password_file", id, peerRef.Peer)
			}
		}
	}

	for _, ver := range versionPaths {
		for _, f := range folderPaths {
			if ver.id == f.id {
				// Own-folder descendant versioning paths (e.g. <folder>/.versions) are permitted;
				// equality and ancestor containment were already rejected in validateFolderVersioning.
				continue
			}
			if PathsOverlap(ver.path, f.path) {
				return fmt.Errorf("folders.%s.versioning.path %q must not overlap folders.%s.path %q", ver.id, ver.path, f.id, f.path)
			}
		}
	}
	return nil
}

func validateFolderVersioning(id string, folder FolderConfig, cleanFolderPath, cleanIdentity, cleanDataDir, cleanSocket string) (string, error) {
	v := folder.Versioning
	if folder.Mode == FolderModeReceiveEncrypted {
		return "", fmt.Errorf("folders.%s (receive_encrypted) does not support versioning", id)
	}
	if folder.Mode == FolderModeSend {
		return "", fmt.Errorf("folders.%s (send) does not support versioning; versioning only applies to sync and receive folders", id)
	}

	switch v.Type {
	case VersioningTrashcan:
		if v.Keep != nil {
			return "", fmt.Errorf("folders.%s.versioning: keep is only valid for type \"simple\"", id)
		}
		if v.MaxAgeDays != nil {
			return "", fmt.Errorf("folders.%s.versioning: max_age_days is only valid for type \"staggered\"", id)
		}
		if v.CleanoutDays != nil && *v.CleanoutDays < 0 {
			return "", fmt.Errorf("folders.%s.versioning.cleanout_days must be >= 0 (got %d)", id, *v.CleanoutDays)
		}
	case VersioningSimple:
		if v.MaxAgeDays != nil {
			return "", fmt.Errorf("folders.%s.versioning: max_age_days is only valid for type \"staggered\"", id)
		}
		if v.Keep != nil && *v.Keep < 1 {
			return "", fmt.Errorf("folders.%s.versioning.keep must be >= 1 (got %d)", id, *v.Keep)
		}
		if v.CleanoutDays != nil && *v.CleanoutDays < 0 {
			return "", fmt.Errorf("folders.%s.versioning.cleanout_days must be >= 0 (got %d)", id, *v.CleanoutDays)
		}
	case VersioningStaggered:
		if v.Keep != nil {
			return "", fmt.Errorf("folders.%s.versioning: keep is only valid for type \"simple\"", id)
		}
		if v.CleanoutDays != nil {
			return "", fmt.Errorf("folders.%s.versioning: cleanout_days is only valid for types \"trashcan\" and \"simple\"", id)
		}
		if v.MaxAgeDays != nil {
			if *v.MaxAgeDays < 0 {
				return "", fmt.Errorf("folders.%s.versioning.max_age_days must be >= 0 (got %d)", id, *v.MaxAgeDays)
			}
			if int64(*v.MaxAgeDays) > math.MaxInt64/86400 {
				return "", fmt.Errorf("folders.%s.versioning.max_age_days exceeds supported range", id)
			}
		}
	default:
		return "", fmt.Errorf("folders.%s.versioning.type %q must be one of trashcan, simple, staggered", id, v.Type)
	}

	if v.CleanupInterval != nil {
		d := v.CleanupInterval.Std()
		if d < 0 || (d > 0 && (d < time.Second || d%time.Second != 0)) {
			return "", fmt.Errorf("folders.%s.versioning.cleanup_interval %q must be 0 or a whole number of seconds (>= 1s)", id, d)
		}
		if d > 365*24*time.Hour {
			return "", fmt.Errorf("folders.%s.versioning.cleanup_interval exceeds 365d maximum", id)
		}
	}

	if v.Path != "" {
		if err := validateNonRootAbsPath(fmt.Sprintf("folders.%s.versioning.path", id), v.Path); err != nil {
			return "", err
		}
		cleanVerPath := filepath.Clean(v.Path)
		if pathContains(cleanVerPath, cleanFolderPath) {
			return "", fmt.Errorf("folders.%s.versioning.path %q must not equal or contain folder path %q", id, cleanVerPath, cleanFolderPath)
		}
		if PathsOverlap(cleanVerPath, cleanIdentity) || PathsOverlap(cleanVerPath, cleanDataDir) {
			return "", fmt.Errorf("folders.%s.versioning.path %q must not overlap identity, data_dir, or runtime_dir", id, cleanVerPath)
		}
		if cleanSocket != "" {
			if PathsOverlap(cleanVerPath, cleanSocket) {
				return "", fmt.Errorf("control.socket %q must not overlap folders.%s.versioning.path %q", cleanSocket, id, cleanVerPath)
			}
			cleanAPIKey := APIKeyPath(cleanSocket)
			if PathsOverlap(cleanVerPath, cleanAPIKey) {
				return "", fmt.Errorf("control API key path %q (derived from control.socket %q) must not overlap folders.%s.versioning.path %q", cleanAPIKey, cleanSocket, id, cleanVerPath)
			}
		}
		return cleanVerPath, nil
	}

	return "", nil
}

// Validate checks all structural and transport invariants of RelayConfig.
func (cfg RelayConfig) Validate() error {
	if cfg.Kind != KindRelay {
		if cfg.Kind == "" {
			return fmt.Errorf("kind is required (must be %q)", KindRelay)
		}
		return &KindMismatchError{Got: cfg.Kind, Expected: KindRelay}
	}
	if strings.ContainsRune(cfg.Binary, 0) {
		return errors.New("binary must not contain NUL bytes")
	}
	if err := validateNonRootAbsPath("identity", cfg.Identity); err != nil {
		return err
	}
	if err := validateHostPort(cfg.Listen, true); err != nil {
		return fmt.Errorf("listen %q: %w", cfg.Listen, err)
	}
	if cfg.ExtAddress != "" {
		if err := validateHostPort(cfg.ExtAddress, false); err != nil {
			return fmt.Errorf("ext_address %q: %w", cfg.ExtAddress, err)
		}
	}
	switch cfg.Protocol {
	case "tcp", "tcp4", "tcp6":
	default:
		return fmt.Errorf("protocol %q must be one of tcp, tcp4, tcp6", cfg.Protocol)
	}
	if cfg.TokenFile != "" {
		if err := validateAbsPath("token_file", cfg.TokenFile); err != nil {
			return err
		}
	}
	if cfg.Limits.PerSession != "" {
		bps, err := ParseByteRate(cfg.Limits.PerSession)
		if err != nil {
			return fmt.Errorf("limits.per_session: %w", err)
		}
		if bps > math.MaxInt32/2 {
			return fmt.Errorf("limits.per_session %q exceeds strelaysrv maximum supported bytes/s", cfg.Limits.PerSession)
		}
	}
	if cfg.Limits.Global != "" {
		bps, err := ParseByteRate(cfg.Limits.Global)
		if err != nil {
			return fmt.Errorf("limits.global: %w", err)
		}
		if bps > math.MaxInt32/2 {
			return fmt.Errorf("limits.global %q exceeds strelaysrv maximum supported bytes/s", cfg.Limits.Global)
		}
	}
	if cfg.NetworkTimeout != nil && cfg.NetworkTimeout.Std() <= 0 {
		return errors.New("network_timeout must be greater than zero")
	}
	if cfg.PingInterval != nil && cfg.PingInterval.Std() <= 0 {
		return errors.New("ping_interval must be greater than zero")
	}
	if cfg.MessageTimeout != nil && cfg.MessageTimeout.Std() <= 0 {
		return errors.New("message_timeout must be greater than zero")
	}
	return nil
}

// LoadSecrets reads and validates every secret file referenced by NodeConfig.
func (cfg NodeConfig) LoadSecrets() (Secrets, error) {
	secrets := Secrets{
		RelayTokens:     make(map[string]string),
		FolderPasswords: make(map[string]map[string]string),
	}

	for _, relayName := range sortedKeys(cfg.Transport.Relays) {
		relay := cfg.Transport.Relays[relayName]
		if relay.TokenFile == "" {
			continue
		}
		token, err := ReadSecretFile(relay.TokenFile)
		if err != nil {
			return Secrets{}, fmt.Errorf("transport.relays.%s.token_file: %w", relayName, err)
		}
		secrets.RelayTokens[relayName] = token
	}

	for _, folderID := range sortedKeys(cfg.Folders) {
		folder := cfg.Folders[folderID]
		for _, peerRef := range folder.Peers {
			if peerRef.PasswordFile == "" {
				continue
			}
			password, err := ReadSecretFile(peerRef.PasswordFile)
			if err != nil {
				return Secrets{}, fmt.Errorf("folders.%s.peers.%s.password_file: %w", folderID, peerRef.Peer, err)
			}
			if secrets.FolderPasswords[folderID] == nil {
				secrets.FolderPasswords[folderID] = make(map[string]string)
			}
			secrets.FolderPasswords[folderID][peerRef.Peer] = password
		}
	}

	return secrets, nil
}

// ReadSecretFile reads a single-line secret from path, stripping trailing CR/LF.
func ReadSecretFile(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("stat secret file %q: %w", path, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("secret path %q is a directory", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read secret file %q: %w", path, err)
	}
	secret := strings.TrimRight(string(raw), "\r\n")
	if strings.TrimSpace(secret) == "" {
		return "", fmt.Errorf("secret file %q is empty", path)
	}
	if strings.ContainsAny(secret, "\r\n") {
		return "", fmt.Errorf("secret file %q must contain a single line", path)
	}
	return secret, nil
}

// ResolveRuntimeDir resolves the ephemeral Syncthing --config directory path using:
// 1. Explicit cfgRuntimeDir from YAML
// 2. systemd $RUNTIME_DIRECTORY (first absolute entry + "/runtime")
// 3. /run/syncd/runtime when running as root on Linux
// 4. $XDG_RUNTIME_DIR/syncd/runtime (Linux user tmpfs)
// 5. os.UserCacheDir()/syncd/runtime (macOS and non-root fallback)
// 6. /run/syncd/runtime
func ResolveRuntimeDir(cfgRuntimeDir, envRuntimeDir string) string {
	cacheDir, _ := os.UserCacheDir()
	return resolveRuntimeDir(
		cfgRuntimeDir,
		envRuntimeDir,
		os.Getenv("XDG_RUNTIME_DIR"),
		cacheDir,
		runtime.GOOS,
		os.Geteuid() == 0,
	)
}

func resolveRuntimeDir(cfgRuntimeDir, systemdRuntimeDir, xdgRuntimeDir, userCacheDir, goos string, isRoot bool) string {
	if trimmed := strings.TrimSpace(cfgRuntimeDir); trimmed != "" {
		return filepath.Clean(trimmed)
	}
	for _, entry := range filepath.SplitList(systemdRuntimeDir) {
		if trimmed := strings.TrimSpace(entry); trimmed != "" && filepath.IsAbs(trimmed) {
			return filepath.Join(filepath.Clean(trimmed), "runtime")
		}
	}
	if goos == "linux" && isRoot {
		return DefaultRuntimeDir
	}
	if trimmed := strings.TrimSpace(xdgRuntimeDir); trimmed != "" && filepath.IsAbs(trimmed) {
		return filepath.Join(filepath.Clean(trimmed), AppName, "runtime")
	}
	if trimmed := strings.TrimSpace(userCacheDir); trimmed != "" && filepath.IsAbs(trimmed) {
		return filepath.Join(filepath.Clean(trimmed), AppName, "runtime")
	}
	return DefaultRuntimeDir
}

func maxUnixSocketPathLen(goos string) int {
	switch goos {
	case "linux":
		return 107
	case "darwin", "freebsd", "netbsd", "openbsd", "dragonfly":
		return 103
	default:
		return 0
	}
}

// APIKeyPath derives the ephemeral API key file path from a control Unix socket path.
func APIKeyPath(controlSocket string) string {
	cleaned := filepath.Clean(controlSocket)
	return strings.TrimSuffix(cleaned, ".sock") + ".key"
}

// ParseRateKiBps parses a positive human bandwidth rate into Syncthing's KiB/s integer unit.
func ParseRateKiBps(raw string) (int, error) {
	bps, err := ParseByteRate(raw)
	if err != nil {
		return 0, err
	}
	kib := (bps + 1023) / 1024
	if kib > math.MaxInt32 {
		return 0, fmt.Errorf("rate %q exceeds maximum supported KiB/s", raw)
	}
	return int(kib), nil
}

// ParseByteRate parses a positive human bandwidth string (e.g. "10MB/s", "5MiB/s", "20Mbps")
// into bytes per second. Explicit zero values are rejected; omit the limit for unlimited.
func ParseByteRate(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("rate string is empty")
	}

	splitIdx := 0
	for splitIdx < len(s) && ((s[splitIdx] >= '0' && s[splitIdx] <= '9') || s[splitIdx] == '.') {
		splitIdx++
	}
	if splitIdx == 0 {
		return 0, fmt.Errorf("invalid rate %q: missing numeric value", raw)
	}
	numStr := s[:splitIdx]
	val, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
		return 0, fmt.Errorf("invalid numeric rate %q", raw)
	}
	if val == 0 {
		return 0, fmt.Errorf("rate %q must be greater than zero (omit for unlimited)", raw)
	}
	unit := strings.TrimSpace(s[splitIdx:])
	if unit == "" {
		return 0, fmt.Errorf("invalid rate %q: missing unit (e.g. KB/s, MB/s, MiB/s)", raw)
	}

	var multiplier float64
	switch unit {
	case "B/s":
		multiplier = 1
	case "KB/s", "kB/s":
		multiplier = 1_000
	case "MB/s":
		multiplier = 1_000_000
	case "GB/s":
		multiplier = 1_000_000_000
	case "KiB/s":
		multiplier = 1024
	case "MiB/s":
		multiplier = 1024 * 1024
	case "GiB/s":
		multiplier = 1024 * 1024 * 1024
	case "bps":
		multiplier = 1.0 / 8.0
	case "kbps", "Kbps":
		multiplier = 1_000.0 / 8.0
	case "Mbps", "mbps":
		multiplier = 1_000_000.0 / 8.0
	case "Gbps", "gbps":
		multiplier = 1_000_000_000.0 / 8.0
	default:
		return 0, fmt.Errorf("unsupported rate unit %q in %q (use B/s, KB/s, MB/s, GB/s, KiB/s, MiB/s, GiB/s, kbps, Mbps, Gbps)", unit, raw)
	}

	bpsFloat := val * multiplier
	if bpsFloat > float64(math.MaxInt64/2) {
		return 0, fmt.Errorf("rate %q overflows bytes/sec", raw)
	}
	if val > 0 && bpsFloat < 1 {
		return 1, nil
	}
	return int64(math.Round(bpsFloat)), nil
}

// ParseDiskSize parses a disk-free threshold (e.g. "1%", "500MB", "10GB", "0").
func ParseDiskSize(raw string) (DiskSize, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return DiskSize{}, errors.New("disk size is empty")
	}
	splitIdx := 0
	for splitIdx < len(s) && ((s[splitIdx] >= '0' && s[splitIdx] <= '9') || s[splitIdx] == '.') {
		splitIdx++
	}
	if splitIdx == 0 {
		return DiskSize{}, fmt.Errorf("invalid disk size %q", raw)
	}
	val, err := strconv.ParseFloat(s[:splitIdx], 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
		return DiskSize{}, fmt.Errorf("invalid disk size number in %q", raw)
	}
	unit := strings.TrimSpace(s[splitIdx:])
	// Normalize shorthand/uppercase aliases to Syncthing's exact Size.BaseValue units.
	switch unit {
	case "":
		if val > 0 {
			return DiskSize{}, fmt.Errorf("disk size %q requires a unit (%%, kB, MB, GB, TB) unless 0", raw)
		}
		unit = "%"
	case "%", "kB", "MB", "GB", "TB":
	case "KB", "K":
		unit = "kB"
	case "M":
		unit = "MB"
	case "G":
		unit = "GB"
	case "T":
		unit = "TB"
	default:
		return DiskSize{}, fmt.Errorf("unsupported disk size unit %q in %q", unit, raw)
	}
	if unit == "%" && val > 100 {
		return DiskSize{}, fmt.Errorf("percentage disk size %q must not exceed 100%%", raw)
	}
	return DiskSize{Value: val, Unit: unit}, nil
}

func validateAbsPath(field, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s is required", field)
	}
	if strings.ContainsRune(value, 0) {
		return fmt.Errorf("%s must not contain NUL bytes", field)
	}
	if !filepath.IsAbs(value) {
		return fmt.Errorf("%s %q must be an absolute path", field, value)
	}
	return nil
}

func validateNonRootAbsPath(field, value string) error {
	if err := validateAbsPath(field, value); err != nil {
		return err
	}
	if isFilesystemRoot(filepath.Clean(value)) {
		return fmt.Errorf("%s %q must not be the filesystem root", field, value)
	}
	return nil
}

func isFilesystemRoot(cleanPath string) bool {
	return filepath.Dir(cleanPath) == cleanPath
}

// PathsOverlap reports whether two absolute paths are lexically equal or one is
// contained within the other. It does not inspect or follow filesystem symlinks.
func PathsOverlap(a, b string) bool {
	cleanA := filepath.Clean(a)
	cleanB := filepath.Clean(b)
	return pathContains(cleanA, cleanB) || pathContains(cleanB, cleanA)
}

func pathContains(cleanParent, cleanChild string) bool {
	if cleanParent == cleanChild {
		return true
	}
	rel, err := filepath.Rel(cleanParent, cleanChild)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func validateDirectTransportURL(raw string, allowEmptyHost bool) error {
	if raw == "" {
		return errors.New("address must not be empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	switch u.Scheme {
	case "tcp", "tcp4", "tcp6", "quic", "quic4", "quic6":
	default:
		return fmt.Errorf("scheme %q is not allowed (use tcp, tcp4, tcp6, quic, quic4, or quic6)", u.Scheme)
	}
	if u.Opaque != "" {
		return fmt.Errorf("transport address %q must include //authority", raw)
	}
	if u.User != nil {
		return errors.New("userinfo is not allowed in transport address")
	}
	if u.Path != "" {
		return fmt.Errorf("unexpected path %q in transport address", u.Path)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("query parameters and fragments are not allowed in direct transport address")
	}
	if err := validateHostPort(u.Host, allowEmptyHost); err != nil {
		return err
	}
	// Syncthing drops non-canonical listener URLs (where url.URL.String() != raw).
	if canonical := u.String(); canonical != raw {
		return fmt.Errorf("transport address must be in canonical form %q", canonical)
	}
	return nil
}

func validateHostPort(addr string, allowEmptyHost bool) error {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("expected host:port: %w", err)
	}
	if strings.TrimSpace(host) != host {
		return errors.New("host must not contain surrounding whitespace")
	}
	if strings.HasPrefix(addr, "[") {
		parsed, parseErr := netip.ParseAddr(host)
		if parseErr != nil || !parsed.Is6() {
			return fmt.Errorf("bracketed host %q must be a valid IPv6 literal", host)
		}
	} else if host == "" {
		if !allowEmptyHost {
			return errors.New("host must not be empty")
		}
	} else if net.ParseIP(host) == nil && !isValidHostname(host) {
		return fmt.Errorf("invalid host %q", host)
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || port < 1 {
		return fmt.Errorf("port %q must be an integer between 1 and 65535", portStr)
	}
	return nil
}

func isValidHostname(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	for _, r := range host {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !isAlphaNum && r != '-' && r != '.' {
			return false
		}
	}
	if strings.HasPrefix(host, ".") || strings.Contains(host, "..") {
		return false
	}
	return true
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

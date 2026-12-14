package compiler

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MagicNeko-Project/syncd/internal/config"
	"github.com/MagicNeko-Project/syncd/internal/identity"
)

const (
	// SchemaVersion 37 is accepted by both Syncthing v1.23+ distro packages
	// and Syncthing v2.x (which migrates forward cleanly inside ephemeral tmpfs).
	SchemaVersion = 37

	redactedSecretValue = "REDACTED"
	defaultMarkerName   = ".stfolder"
)

// Options controls XML rendering behavior.
type Options struct {
	LocalDeviceID identity.DeviceID
	LocalHostname string
	Secrets       config.Secrets
	RedactSecrets bool
}

// Render compiles a validated declarative NodeConfig into a hardened Syncthing config.xml.
func Render(cfg config.NodeConfig, opts Options) ([]byte, error) {
	if opts.LocalDeviceID.IsZero() {
		return nil, errors.New("local device ID is required")
	}

	localName := strings.TrimSpace(cfg.Name)
	if localName == "" {
		localName = strings.TrimSpace(opts.LocalHostname)
	}
	if localName == "" {
		if h, err := os.Hostname(); err == nil {
			localName = strings.TrimSpace(h)
		}
	}

	relayURIs, err := compileRelayURIs(cfg.Transport.Relays, opts.Secrets.RelayTokens, opts.RedactSecrets)
	if err != nil {
		return nil, err
	}

	peerIDs := make(map[string]identity.DeviceID, len(cfg.Peers))
	for name, peer := range cfg.Peers {
		id, err := identity.ParseDeviceID(peer.ID)
		if err != nil {
			return nil, fmt.Errorf("peers.%s.id: %w", name, err)
		}
		if id == opts.LocalDeviceID {
			return nil, fmt.Errorf("peers.%s.id matches the local node identity (%s)", name, id)
		}
		peerIDs[name] = id
	}

	devices := buildDevices(cfg, opts.LocalDeviceID, localName, peerIDs, relayURIs)
	folders, err := buildFolders(cfg, opts.LocalDeviceID, peerIDs, opts.Secrets.FolderPasswords, opts.RedactSecrets)
	if err != nil {
		return nil, err
	}

	xmlOpts, err := buildOptions(cfg, relayURIs)
	if err != nil {
		return nil, err
	}

	doc := xmlConfiguration{
		Version: SchemaVersion,
		Folders: folders,
		Devices: devices,
		GUI:     buildGUI(cfg.ControlSocketPath()),
		Options: xmlOpts,
	}

	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "    ")
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("encode config.xml: %w", err)
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

func compileRelayURIs(relays map[string]config.RelayTarget, tokens map[string]string, redact bool) (map[string]string, error) {
	result := make(map[string]string, len(relays))
	for _, name := range sortedMapKeys(relays) {
		relay := relays[name]
		relayID, err := identity.ParseDeviceID(relay.ID)
		if err != nil {
			return nil, fmt.Errorf("transport.relays.%s.id: %w", name, err)
		}

		query := make(url.Values)
		query.Set("id", relayID.String())
		if relay.TokenFile != "" {
			if redact {
				query.Set("token", redactedSecretValue)
			} else {
				token := tokens[name]
				if token == "" {
					return nil, fmt.Errorf("missing loaded token for relay %q", name)
				}
				query.Set("token", token)
			}
		}

		u := url.URL{
			Scheme:   "relay",
			Host:     relay.Address,
			Path:     "/",
			RawQuery: query.Encode(),
		}
		result[name] = u.String()
	}
	return result, nil
}

func buildDevices(
	cfg config.NodeConfig,
	localID identity.DeviceID,
	localName string,
	peerIDs map[string]identity.DeviceID,
	relayURIs map[string]string,
) []xmlDevice {
	type deviceWithID struct {
		id  identity.DeviceID
		xml xmlDevice
	}

	entries := make([]deviceWithID, 0, len(cfg.Peers)+1)
	entries = append(entries, deviceWithID{
		id: localID,
		xml: xmlDevice{
			ID:                       localID.String(),
			Name:                     localName,
			Compression:              config.DefaultCompression,
			Introducer:               false,
			SkipIntroductionRemovals: false,
			IntroducedBy:             "",
			Addresses:                []string{"dynamic"},
			Paused:                   false,
			AutoAcceptFolders:        false,
			Untrusted:                false,
		},
	})

	for _, name := range sortedMapKeys(cfg.Peers) {
		peer := cfg.Peers[name]
		peerID := peerIDs[name]

		extra := 0
		if cfg.Transport.LocalDiscovery || (len(peer.Endpoints) == 0 && len(peer.Relays) == 0) {
			extra = 1
		}
		addresses := make([]string, 0, len(peer.Endpoints)+len(peer.Relays)+extra)
		for _, ep := range peer.Endpoints {
			addresses = append(addresses, strings.TrimSpace(ep))
		}
		for _, relayName := range peer.Relays {
			addresses = append(addresses, relayURIs[relayName])
		}
		// Include "dynamic" when local_discovery is enabled (Syncthing's resolveDeviceAddrs
		// only queries local discovery for peers with "dynamic") or for roaming peers with
		// no static addresses (zero outbound I/O when all discovery is disabled).
		if cfg.Transport.LocalDiscovery || len(addresses) == 0 {
			addresses = append(addresses, "dynamic")
		}

		entries = append(entries, deviceWithID{
			id: peerID,
			xml: xmlDevice{
				ID:                       peerID.String(),
				Name:                     name,
				Compression:              peer.Compression,
				Introducer:               false,
				SkipIntroductionRemovals: false,
				IntroducedBy:             "",
				Addresses:                addresses,
				Paused:                   peer.Paused,
				AutoAcceptFolders:        false,
				Untrusted:                peer.Untrusted,
			},
		})
	}

	slices.SortFunc(entries, func(a, b deviceWithID) int {
		return a.id.Compare(b.id)
	})

	out := make([]xmlDevice, len(entries))
	for i, e := range entries {
		out[i] = e.xml
	}
	return out
}

func buildFolders(
	cfg config.NodeConfig,
	localID identity.DeviceID,
	peerIDs map[string]identity.DeviceID,
	folderPasswords map[string]map[string]string,
	redact bool,
) ([]xmlFolder, error) {
	folderIDs := sortedMapKeys(cfg.Folders)
	out := make([]xmlFolder, 0, len(folderIDs))

	for _, id := range folderIDs {
		folder := cfg.Folders[id]

		folderType, err := syncthingFolderType(folder.Mode)
		if err != nil {
			return nil, fmt.Errorf("folders.%s.mode: %w", id, err)
		}

		minDiskFree, err := config.ParseDiskSize(folder.MinDiskFree)
		if err != nil {
			return nil, fmt.Errorf("folders.%s.min_disk_free: %w", id, err)
		}

		rescanS := int(config.DefaultRescanInterval / time.Second)
		if folder.RescanInterval != nil {
			rescanS = int(folder.RescanInterval.Std() / time.Second)
		}

		fsWatcher := true
		if folder.FSWatcher != nil {
			fsWatcher = *folder.FSWatcher
		}

		maxConflicts := config.DefaultMaxConflicts
		if folder.Conflicts != nil {
			maxConflicts = *folder.Conflicts
		}

		preservePerms := true
		if folder.Preserve.Permissions != nil {
			preservePerms = *folder.Preserve.Permissions
		}
		ignorePerms := !preservePerms
		if folder.Mode == config.FolderModeReceiveEncrypted {
			ignorePerms = true
		}

		type folderDevWithID struct {
			id  identity.DeviceID
			xml xmlFolderDevice
		}
		devEntries := make([]folderDevWithID, 0, len(folder.Peers)+1)
		devEntries = append(devEntries, folderDevWithID{
			id: localID,
			xml: xmlFolderDevice{
				ID:           localID.String(),
				IntroducedBy: "",
			},
		})

		for _, peerRef := range folder.Peers {
			peerID, ok := peerIDs[peerRef.Peer]
			if !ok {
				return nil, fmt.Errorf("folders.%s.peers references unknown peer %q", id, peerRef.Peer)
			}

			var password string
			if peerRef.PasswordFile != "" {
				if redact {
					password = redactedSecretValue
				} else {
					if folderPasswords[id] == nil || folderPasswords[id][peerRef.Peer] == "" {
						return nil, fmt.Errorf("missing loaded password for folder %q peer %q", id, peerRef.Peer)
					}
					password = folderPasswords[id][peerRef.Peer]
				}
			}

			devEntries = append(devEntries, folderDevWithID{
				id: peerID,
				xml: xmlFolderDevice{
					ID:                 peerID.String(),
					IntroducedBy:       "",
					EncryptionPassword: password,
				},
			})
		}

		slices.SortFunc(devEntries, func(a, b folderDevWithID) int {
			return a.id.Compare(b.id)
		})

		xmlDevs := make([]xmlFolderDevice, len(devEntries))
		for i, d := range devEntries {
			xmlDevs[i] = d.xml
		}

		versioning, err := buildFolderVersioning(folder.Versioning)
		if err != nil {
			return nil, fmt.Errorf("folders.%s.versioning: %w", id, err)
		}

		out = append(out, xmlFolder{
			ID:               id,
			Label:            folder.Label,
			Path:             folder.Path,
			Type:             folderType,
			RescanIntervalS:  rescanS,
			FSWatcherEnabled: fsWatcher,
			FSWatcherDelayS:  10,
			IgnorePerms:      ignorePerms,
			AutoNormalize:    true,
			FilesystemType:   "basic",
			Devices:          xmlDevs,
			MinDiskFree: xmlSize{
				Unit:  minDiskFree.Unit,
				Value: minDiskFree.Value,
			},
			Versioning:    versioning,
			MaxConflicts:  maxConflicts,
			MarkerName:    defaultMarkerName,
			Paused:        folder.Paused,
			SyncOwnership: folder.Preserve.Ownership,
			SendOwnership: folder.Preserve.Ownership,
			SyncXattrs:    folder.Preserve.Xattrs,
			SendXattrs:    folder.Preserve.Xattrs,
		})
	}

	return out, nil
}

func buildGUI(controlSocket string) xmlGUI {
	if controlSocket == "" {
		return xmlGUI{
			Enabled:             false,
			UseTLS:              false,
			SendBasicAuthPrompt: false,
			Address:             "",
		}
	}
	return xmlGUI{
		Enabled:               true,
		UseTLS:                false,
		SendBasicAuthPrompt:   false,
		Address:               controlSocket,
		UnixSocketPermissions: "0600",
	}
}

func buildOptions(cfg config.NodeConfig, relayURIs map[string]string) (xmlOptions, error) {
	listenAddrs := make([]string, 0, len(cfg.Transport.Listen)+len(relayURIs))
	for _, addr := range cfg.Transport.Listen {
		listenAddrs = append(listenAddrs, strings.TrimSpace(addr))
	}
	for _, relayName := range sortedMapKeys(relayURIs) {
		listenAddrs = append(listenAddrs, relayURIs[relayName])
	}
	// Syncthing's ReadXML pre-populates RawListenAddresses with ["default"] before
	// decoding XML; emit an explicit empty element when outbound-only so defaults
	// are overwritten cleanly.
	if len(listenAddrs) == 0 {
		listenAddrs = []string{""}
	}

	var maxSendKbps, maxRecvKbps int
	if cfg.Transport.Limits.Send != "" {
		val, err := config.ParseRateKiBps(cfg.Transport.Limits.Send)
		if err != nil {
			return xmlOptions{}, fmt.Errorf("transport.limits.send: %w", err)
		}
		maxSendKbps = val
	}
	if cfg.Transport.Limits.Recv != "" {
		val, err := config.ParseRateKiBps(cfg.Transport.Limits.Recv)
		if err != nil {
			return xmlOptions{}, fmt.Errorf("transport.limits.recv: %w", err)
		}
		maxRecvKbps = val
	}

	limitLAN := maxSendKbps > 0 || maxRecvKbps > 0
	if cfg.Transport.Limits.LAN != nil {
		limitLAN = *cfg.Transport.Limits.LAN
	}

	return xmlOptions{
		ListenAddresses:         listenAddrs,
		GlobalAnnounceServers:   []string{""},
		GlobalAnnounceEnabled:   false,
		LocalAnnounceEnabled:    cfg.Transport.LocalDiscovery,
		MaxSendKbps:             maxSendKbps,
		MaxRecvKbps:             maxRecvKbps,
		LimitBandwidthInLan:     limitLAN,
		RelaysEnabled:           len(cfg.Transport.Relays) > 0,
		StartBrowser:            false,
		NATEnabled:              false,
		URAccepted:              -1,
		URSeen:                  3,
		URURL:                   "",
		AutoUpgradeIntervalH:    0,
		ReleasesURL:             "",
		OverwriteRemoteDevNames: false,
		CrashReportingURL:       "",
		CrashReportingEnabled:   false,
		StunKeepaliveStartS:     0,
		StunKeepaliveMinS:       0,
		StunServers:             []string{""},
		AnnounceLANAddresses:    cfg.Transport.LocalDiscovery,
	}, nil
}

func buildFolderVersioning(v *config.FolderVersioningConfig) (*xmlVersioning, error) {
	if v == nil {
		return nil, nil
	}

	cleanupS := int(config.DefaultVersioningCleanupInterval / time.Second)
	if v.CleanupInterval != nil {
		cleanupS = int(v.CleanupInterval.Std() / time.Second)
	}

	var params []xmlVersioningParam
	switch v.Type {
	case config.VersioningTrashcan:
		days := config.DefaultVersioningCleanoutDays
		if v.CleanoutDays != nil {
			days = *v.CleanoutDays
		}
		params = []xmlVersioningParam{
			{Key: "cleanoutDays", Val: strconv.Itoa(days)},
		}
	case config.VersioningSimple:
		days := config.DefaultVersioningCleanoutDays
		if v.CleanoutDays != nil {
			days = *v.CleanoutDays
		}
		keep := config.DefaultVersioningKeep
		if v.Keep != nil {
			keep = *v.Keep
		}
		params = []xmlVersioningParam{
			{Key: "cleanoutDays", Val: strconv.Itoa(days)},
			{Key: "keep", Val: strconv.Itoa(keep)},
		}
	case config.VersioningStaggered:
		days := config.DefaultVersioningStaggeredMaxAge
		if v.MaxAgeDays != nil {
			days = *v.MaxAgeDays
		}
		params = []xmlVersioningParam{
			{Key: "maxAge", Val: strconv.FormatInt(int64(days)*86400, 10)},
		}
	default:
		return nil, fmt.Errorf("unsupported versioning type %q", v.Type)
	}

	return &xmlVersioning{
		Type:             v.Type,
		Params:           params,
		CleanupIntervalS: cleanupS,
		FSPath:           v.Path,
		FSType:           "basic",
	}, nil
}

func syncthingFolderType(mode string) (string, error) {
	switch mode {
	case config.FolderModeSync:
		return "sendreceive", nil
	case config.FolderModeSend:
		return "sendonly", nil
	case config.FolderModeReceive:
		return "receiveonly", nil
	case config.FolderModeReceiveEncrypted:
		return "receiveencrypted", nil
	default:
		return "", fmt.Errorf("unsupported folder mode %q", mode)
	}
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

type xmlConfiguration struct {
	XMLName xml.Name    `xml:"configuration"`
	Version int         `xml:"version,attr"`
	Folders []xmlFolder `xml:"folder"`
	Devices []xmlDevice `xml:"device"`
	GUI     xmlGUI      `xml:"gui"`
	Options xmlOptions  `xml:"options"`
}

type xmlFolder struct {
	ID               string            `xml:"id,attr"`
	Label            string            `xml:"label,attr"`
	Path             string            `xml:"path,attr"`
	Type             string            `xml:"type,attr"`
	RescanIntervalS  int               `xml:"rescanIntervalS,attr"`
	FSWatcherEnabled bool              `xml:"fsWatcherEnabled,attr"`
	FSWatcherDelayS  int               `xml:"fsWatcherDelayS,attr"`
	IgnorePerms      bool              `xml:"ignorePerms,attr"`
	AutoNormalize    bool              `xml:"autoNormalize,attr"`
	FilesystemType   string            `xml:"filesystemType"`
	Devices          []xmlFolderDevice `xml:"device"`
	MinDiskFree      xmlSize           `xml:"minDiskFree"`
	Versioning       *xmlVersioning    `xml:"versioning,omitempty"`
	MaxConflicts     int               `xml:"maxConflicts"`
	MarkerName       string            `xml:"markerName"`
	Paused           bool              `xml:"paused"`
	SyncOwnership    bool              `xml:"syncOwnership"`
	SendOwnership    bool              `xml:"sendOwnership"`
	SyncXattrs       bool              `xml:"syncXattrs"`
	SendXattrs       bool              `xml:"sendXattrs"`
}

type xmlFolderDevice struct {
	ID                 string `xml:"id,attr"`
	IntroducedBy       string `xml:"introducedBy,attr"`
	EncryptionPassword string `xml:"encryptionPassword,omitempty"`
}

type xmlSize struct {
	Unit  string  `xml:"unit,attr"`
	Value float64 `xml:",chardata"`
}

type xmlVersioning struct {
	Type             string               `xml:"type,attr"`
	Params           []xmlVersioningParam `xml:"param"`
	CleanupIntervalS int                  `xml:"cleanupIntervalS"`
	FSPath           string               `xml:"fsPath"`
	FSType           string               `xml:"fsType"`
}

type xmlVersioningParam struct {
	Key string `xml:"key,attr"`
	Val string `xml:"val,attr"`
}

type xmlDevice struct {
	ID                       string   `xml:"id,attr"`
	Name                     string   `xml:"name,attr"`
	Compression              string   `xml:"compression,attr"`
	Introducer               bool     `xml:"introducer,attr"`
	SkipIntroductionRemovals bool     `xml:"skipIntroductionRemovals,attr"`
	IntroducedBy             string   `xml:"introducedBy,attr"`
	Addresses                []string `xml:"address"`
	Paused                   bool     `xml:"paused"`
	AutoAcceptFolders        bool     `xml:"autoAcceptFolders"`
	Untrusted                bool     `xml:"untrusted"`
}

type xmlGUI struct {
	Enabled               bool   `xml:"enabled,attr"`
	UseTLS                bool   `xml:"tls,attr"`
	SendBasicAuthPrompt   bool   `xml:"sendBasicAuthPrompt,attr"`
	Address               string `xml:"address"`
	UnixSocketPermissions string `xml:"unixSocketPermissions,omitempty"`
}

type xmlOptions struct {
	ListenAddresses         []string `xml:"listenAddress"`
	GlobalAnnounceServers   []string `xml:"globalAnnounceServer"`
	GlobalAnnounceEnabled   bool     `xml:"globalAnnounceEnabled"`
	LocalAnnounceEnabled    bool     `xml:"localAnnounceEnabled"`
	MaxSendKbps             int      `xml:"maxSendKbps"`
	MaxRecvKbps             int      `xml:"maxRecvKbps"`
	LimitBandwidthInLan     bool     `xml:"limitBandwidthInLan"`
	RelaysEnabled           bool     `xml:"relaysEnabled"`
	StartBrowser            bool     `xml:"startBrowser"`
	NATEnabled              bool     `xml:"natEnabled"`
	URAccepted              int      `xml:"urAccepted"`
	URSeen                  int      `xml:"urSeen"`
	URURL                   string   `xml:"urURL"`
	AutoUpgradeIntervalH    int      `xml:"autoUpgradeIntervalH"`
	ReleasesURL             string   `xml:"releasesURL"`
	OverwriteRemoteDevNames bool     `xml:"overwriteRemoteDeviceNamesOnConnect"`
	CrashReportingURL       string   `xml:"crashReportingURL"`
	CrashReportingEnabled   bool     `xml:"crashReportingEnabled"`
	StunKeepaliveStartS     int      `xml:"stunKeepaliveStartS"`
	StunKeepaliveMinS       int      `xml:"stunKeepaliveMinS"`
	StunServers             []string `xml:"stunServer"`
	AnnounceLANAddresses    bool     `xml:"announceLANAddresses"`
}

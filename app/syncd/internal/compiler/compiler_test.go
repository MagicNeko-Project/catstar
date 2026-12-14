package compiler

import (
	"encoding/xml"
	"slices"
	"strings"
	"testing"

	"github.com/MagicNeko-Project/syncd/internal/config"
	"github.com/MagicNeko-Project/syncd/internal/identity"
)

func testID(seed string) identity.DeviceID {
	return identity.DeviceIDFromCertDER([]byte(seed))
}

// decodeWithSyncthingDefaults mirrors Syncthing's config loading defaults:
// scalar defaults are pre-populated prior to XML decode, and omitted slice
// elements fall back to ["default"] when absent from the XML document.
func decodeWithSyncthingDefaults(t *testing.T, xmlBytes []byte) xmlConfiguration {
	t.Helper()
	doc := xmlConfiguration{
		GUI: xmlGUI{
			Enabled: true,
			Address: "127.0.0.1:8384",
		},
		Options: xmlOptions{
			GlobalAnnounceEnabled: true,
			LocalAnnounceEnabled:  true,
			RelaysEnabled:         true,
			StartBrowser:          true,
			NATEnabled:            true,
			URAccepted:            0,
			URURL:                 "https://data.syncthing.net/newdata",
			AutoUpgradeIntervalH:  12,
			ReleasesURL:           "https://upgrades.syncthing.net/meta.json",
			CrashReportingEnabled: true,
			CrashReportingURL:     "https://crash.syncthing.net/newcrash",
			StunKeepaliveStartS:   180,
			StunKeepaliveMinS:     20,
			AnnounceLANAddresses:  true,
		},
	}
	if err := xml.Unmarshal(xmlBytes, &doc); err != nil {
		t.Fatalf("xml.Unmarshal failed: %v\n%s", err, string(xmlBytes))
	}
	if len(doc.Options.ListenAddresses) == 0 {
		doc.Options.ListenAddresses = []string{"default"}
	}
	if len(doc.Options.GlobalAnnounceServers) == 0 {
		doc.Options.GlobalAnnounceServers = []string{"default"}
	}
	if len(doc.Options.StunServers) == 0 {
		doc.Options.StunServers = []string{"default"}
	}
	return doc
}

func TestRenderOutboundOnlyOverridesSyncthingDefaults(t *testing.T) {
	localID := testID("local-laptop")
	hubID := testID("hub-nas")

	cfg, err := config.ParseNode([]byte(`
kind: node
name: laptop
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
peers:
  hub:
    id: ` + hubID.String() + `
    endpoints:
      - tcp://10.10.0.1:22000
folders:
  docs:
    path: /home/user/docs
    mode: send
    peers: [hub]
`))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	rendered, err := Render(cfg, Options{LocalDeviceID: localID})
	if err != nil {
		t.Fatalf("Render failed: %v", err)
	}

	doc := decodeWithSyncthingDefaults(t, rendered)

	if doc.Version != SchemaVersion {
		t.Fatalf("version got %d, want %d", doc.Version, SchemaVersion)
	}
	if doc.GUI.Enabled {
		t.Fatal("expected GUI disabled when control is omitted")
	}
	if doc.GUI.Address != "" {
		t.Fatalf("expected empty GUI address, got %q", doc.GUI.Address)
	}

	// Verify every single traffic-lockdown invariant overrides Syncthing defaults.
	if !slices.Equal(doc.Options.ListenAddresses, []string{""}) {
		t.Fatalf("outbound-only listenAddresses got %#v, want [\"\"]", doc.Options.ListenAddresses)
	}
	if !slices.Equal(doc.Options.GlobalAnnounceServers, []string{""}) {
		t.Fatalf("globalAnnounceServers got %#v, want [\"\"]", doc.Options.GlobalAnnounceServers)
	}
	if !slices.Equal(doc.Options.StunServers, []string{""}) {
		t.Fatalf("stunServers got %#v, want [\"\"]", doc.Options.StunServers)
	}
	if doc.Options.GlobalAnnounceEnabled {
		t.Fatal("globalAnnounceEnabled must be false")
	}
	if doc.Options.LocalAnnounceEnabled {
		t.Fatal("localAnnounceEnabled must be false by default")
	}
	if doc.Options.RelaysEnabled {
		t.Fatal("relaysEnabled must be false when no private relays are configured")
	}
	if doc.Options.NATEnabled {
		t.Fatal("natEnabled must be false")
	}
	if doc.Options.StartBrowser {
		t.Fatal("startBrowser must be false")
	}
	if doc.Options.URAccepted != -1 || doc.Options.URURL != "" {
		t.Fatalf("usage reporting not disabled: urAccepted=%d urURL=%q", doc.Options.URAccepted, doc.Options.URURL)
	}
	if doc.Options.CrashReportingEnabled || doc.Options.CrashReportingURL != "" {
		t.Fatalf("crash reporting not disabled: enabled=%v url=%q", doc.Options.CrashReportingEnabled, doc.Options.CrashReportingURL)
	}
	if doc.Options.AutoUpgradeIntervalH != 0 || doc.Options.ReleasesURL != "" {
		t.Fatalf("auto upgrade not disabled: interval=%d url=%q", doc.Options.AutoUpgradeIntervalH, doc.Options.ReleasesURL)
	}
	if doc.Options.StunKeepaliveStartS != 0 || doc.Options.StunKeepaliveMinS != 0 {
		t.Fatalf("STUN keepalive not disabled: start=%d min=%d", doc.Options.StunKeepaliveStartS, doc.Options.StunKeepaliveMinS)
	}
	if doc.Options.OverwriteRemoteDevNames {
		t.Fatal("overwriteRemoteDeviceNamesOnConnect must be false")
	}
	if strings.Contains(string(rendered), "<apikey>") {
		t.Fatal("config.xml must never contain an API key")
	}
	if doc.Folders[0].Type != "sendonly" {
		t.Fatalf("folder type got %q, want sendonly", doc.Folders[0].Type)
	}
}

func TestRenderPrivateRelaysUntrustedE2EAndRedaction(t *testing.T) {
	localID := testID("local-workstation")
	relayID := testID("private-relay")
	nasID := testID("peer-nas")
	vpsID := testID("peer-vps")
	roamID := testID("peer-roaming")

	cfg, err := config.ParseNode([]byte(`
kind: node
name: workstation
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
control:
  socket: /run/syncd/api.sock
transport:
  listen:
    - tcp://0.0.0.0:22000
  relays:
    primary:
      address: relay.example.com:22067
      id: ` + relayID.String() + `
      token_file: /etc/syncd/relay.token
  limits:
    send: 20MiB/s
    recv: 50MiB/s
peers:
  nas:
    id: ` + nasID.String() + `
    endpoints:
      - tcp://10.10.0.2:22000
    relays: [primary]
  vps:
    id: ` + vpsID.String() + `
    endpoints:
      - tcp://vps.example.com:22000
    untrusted: true
  roaming:
    id: ` + roamID.String() + `
folders:
  notes:
    path: /home/user/notes
    mode: sync
    peers:
      - nas
      - roaming
      - peer: vps
        password_file: /etc/syncd/notes.pass
    conflicts: 5
    preserve:
      permissions: false
      ownership: true
      xattrs: true
`))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	secrets := config.Secrets{
		RelayTokens: map[string]string{
			"primary": "tok+with=special&chars",
		},
		FolderPasswords: map[string]map[string]string{
			"notes": {
				"vps": "super-secret-e2e-pass",
			},
		},
	}

	// Render unredacted
	rawXML, err := Render(cfg, Options{
		LocalDeviceID: localID,
		Secrets:       secrets,
		RedactSecrets: false,
	})
	if err != nil {
		t.Fatalf("Render unredacted failed: %v", err)
	}
	doc := decodeWithSyncthingDefaults(t, rawXML)

	if !doc.GUI.Enabled || doc.GUI.Address != "/run/syncd/api.sock" || doc.GUI.UnixSocketPermissions != "0600" {
		t.Fatalf("unexpected GUI config: %+v", doc.GUI)
	}
	if !doc.Options.RelaysEnabled {
		t.Fatal("expected relaysEnabled=true when private relay is configured")
	}
	if doc.Options.MaxSendKbps != 20480 || doc.Options.MaxRecvKbps != 51200 {
		t.Fatalf("bandwidth limits got send=%d recv=%d, want 20480/51200", doc.Options.MaxSendKbps, doc.Options.MaxRecvKbps)
	}
	if !doc.Options.LimitBandwidthInLan {
		t.Fatal("expected limitBandwidthInLan=true by default when transport.limits is configured")
	}

	wantRelayURI := "relay://relay.example.com:22067/?id=" + relayID.String() + "&token=tok%2Bwith%3Dspecial%26chars"
	wantListen := []string{"tcp://0.0.0.0:22000", wantRelayURI}
	if !slices.Equal(doc.Options.ListenAddresses, wantListen) {
		t.Fatalf("listenAddresses got %v, want %v", doc.Options.ListenAddresses, wantListen)
	}

	devByName := make(map[string]xmlDevice, len(doc.Devices))
	for _, d := range doc.Devices {
		devByName[d.Name] = d
		if d.Introducer || d.AutoAcceptFolders {
			t.Fatalf("device %q has forbidden introducer/autoAcceptFolders enabled", d.Name)
		}
	}
	if !slices.Equal(devByName["nas"].Addresses, []string{"tcp://10.10.0.2:22000", wantRelayURI}) {
		t.Fatalf("nas addresses got %v", devByName["nas"].Addresses)
	}
	if !slices.Equal(devByName["roaming"].Addresses, []string{"dynamic"}) {
		t.Fatalf("roaming peer addresses got %v, want [dynamic]", devByName["roaming"].Addresses)
	}
	if !devByName["vps"].Untrusted {
		t.Fatal("expected vps untrusted=true")
	}

	folder := doc.Folders[0]
	if !folder.IgnorePerms || !folder.SyncOwnership || !folder.SendOwnership || !folder.SyncXattrs || !folder.SendXattrs {
		t.Fatalf("folder preserve flags mismatch: %+v", folder)
	}
	if folder.MaxConflicts != 5 {
		t.Fatalf("maxConflicts got %d, want 5", folder.MaxConflicts)
	}
	var foundPassword string
	for _, fd := range folder.Devices {
		if fd.ID == vpsID.String() {
			foundPassword = fd.EncryptionPassword
		}
	}
	if foundPassword != "super-secret-e2e-pass" {
		t.Fatalf("untrusted peer encryptionPassword got %q", foundPassword)
	}

	// Render redacted: secrets must never appear in XML output
	redactedXML, err := Render(cfg, Options{
		LocalDeviceID: localID,
		Secrets:       secrets,
		RedactSecrets: true,
	})
	if err != nil {
		t.Fatalf("Render redacted failed: %v", err)
	}
	redactedStr := string(redactedXML)
	if strings.Contains(redactedStr, "super-secret-e2e-pass") {
		t.Fatal("redacted output leaked folder encryption password")
	}
	if strings.Contains(redactedStr, "tok%2Bwith") || strings.Contains(redactedStr, "tok+with") {
		t.Fatal("redacted output leaked relay token")
	}
	if !strings.Contains(redactedStr, "REDACTED") {
		t.Fatal("redacted output missing REDACTED placeholder")
	}
}

func TestRenderRejectsSelfPeer(t *testing.T) {
	localID := testID("self-node")
	cfg, err := config.ParseNode([]byte(`
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
peers:
  myself:
    id: ` + localID.String() + `
`))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if _, err := Render(cfg, Options{LocalDeviceID: localID}); err == nil {
		t.Fatal("expected error when peers contains local device ID")
	}
}

func TestRenderBandwidthLimitLANOptOut(t *testing.T) {
	localID := testID("local-lan-optout")
	cfg, err := config.ParseNode([]byte(`
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
transport:
  limits:
    send: 10MB/s
    lan: false
`))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	rendered, err := Render(cfg, Options{LocalDeviceID: localID})
	if err != nil {
		t.Fatalf("Render failed: %v", err)
	}
	doc := decodeWithSyncthingDefaults(t, rendered)
	if doc.Options.MaxSendKbps == 0 {
		t.Fatal("expected non-zero maxSendKbps")
	}
	if doc.Options.LimitBandwidthInLan {
		t.Fatal("expected limitBandwidthInLan=false when transport.limits.lan is explicitly false")
	}
}

func TestRenderFolderVersioning(t *testing.T) {
	localID := testID("versioning-node")
	cfg, err := config.ParseNode([]byte(`
kind: node
identity: /var/lib/syncd/id
data_dir: /var/lib/syncd/data
folders:
  plain:
    path: /srv/plain
  trash:
    path: /srv/trash
    versioning:
      type: trashcan
      cleanout_days: 14
  simple:
    path: /srv/simple
    versioning:
      type: simple
      keep: 7
      cleanout_days: 30
      cleanup_interval: 2h
      path: /var/backups/simple-versions
  staggered-default:
    path: /srv/stag-def
    versioning:
      type: staggered
  staggered-forever:
    path: /srv/stag-inf
    versioning:
      type: staggered
      max_age_days: 0
      cleanup_interval: 0
`))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	rawXML, err := Render(cfg, Options{LocalDeviceID: localID})
	if err != nil {
		t.Fatalf("Render failed: %v", err)
	}

	var doc xmlConfiguration
	if err := xml.Unmarshal(rawXML, &doc); err != nil {
		t.Fatalf("xml.Unmarshal failed: %v", err)
	}

	byID := make(map[string]xmlFolder, len(doc.Folders))
	for _, f := range doc.Folders {
		byID[f.ID] = f
	}

	if byID["plain"].Versioning != nil {
		t.Fatalf("expected nil versioning for plain folder, got %+v", byID["plain"].Versioning)
	}

	trash := byID["trash"].Versioning
	if trash == nil || trash.Type != "trashcan" || trash.CleanupIntervalS != 3600 || trash.FSPath != "" || trash.FSType != "basic" {
		t.Fatalf("unexpected trashcan versioning: %+v", trash)
	}
	if !slices.Equal(trash.Params, []xmlVersioningParam{{Key: "cleanoutDays", Val: "14"}}) {
		t.Fatalf("unexpected trashcan params: %+v", trash.Params)
	}

	simple := byID["simple"].Versioning
	if simple == nil || simple.Type != "simple" || simple.CleanupIntervalS != 7200 || simple.FSPath != "/var/backups/simple-versions" || simple.FSType != "basic" {
		t.Fatalf("unexpected simple versioning: %+v", simple)
	}
	wantSimpleParams := []xmlVersioningParam{
		{Key: "cleanoutDays", Val: "30"},
		{Key: "keep", Val: "7"},
	}
	if !slices.Equal(simple.Params, wantSimpleParams) {
		t.Fatalf("unexpected simple params: %+v, want %+v", simple.Params, wantSimpleParams)
	}

	stagDef := byID["staggered-default"].Versioning
	if stagDef == nil || stagDef.Type != "staggered" || !slices.Equal(stagDef.Params, []xmlVersioningParam{{Key: "maxAge", Val: "31536000"}}) {
		t.Fatalf("unexpected staggered-default versioning: %+v", stagDef)
	}

	stagInf := byID["staggered-forever"].Versioning
	if stagInf == nil || stagInf.Type != "staggered" || stagInf.CleanupIntervalS != 0 || !slices.Equal(stagInf.Params, []xmlVersioningParam{{Key: "maxAge", Val: "0"}}) {
		t.Fatalf("unexpected staggered-forever versioning: %+v", stagInf)
	}
}

func TestRenderLocalDiscoveryAddsDynamicToPeers(t *testing.T) {
	localID := testID("local-disc-self")
	relayID := testID("local-disc-relay")
	relayOnlyID := testID("local-disc-relay-only")
	epAndRelayID := testID("local-disc-ep-relay")
	epOnlyID := testID("local-disc-ep-only")
	roamingID := testID("local-disc-roaming")

	cfg, err := config.ParseNode([]byte(`
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
transport:
  listen:
    - tcp://0.0.0.0:22000
  local_discovery: true
  relays:
    primary:
      address: relay.example.com:22067
      id: ` + relayID.String() + `
peers:
  relay-only:
    id: ` + relayOnlyID.String() + `
    relays: [primary]
  endpoint-and-relay:
    id: ` + epAndRelayID.String() + `
    endpoints:
      - tcp://10.10.0.2:22000
    relays: [primary]
  endpoint-only:
    id: ` + epOnlyID.String() + `
    endpoints:
      - tcp://vps.example.com:22000
  roaming:
    id: ` + roamingID.String() + `
`))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	rendered, err := Render(cfg, Options{LocalDeviceID: localID})
	if err != nil {
		t.Fatalf("Render failed: %v", err)
	}
	doc := decodeWithSyncthingDefaults(t, rendered)

	if !doc.Options.LocalAnnounceEnabled || !doc.Options.AnnounceLANAddresses {
		t.Fatalf("expected local discovery enabled in options: %+v", doc.Options)
	}
	if doc.Options.GlobalAnnounceEnabled || doc.Options.NATEnabled || doc.Options.StunKeepaliveStartS != 0 || doc.Options.StunKeepaliveMinS != 0 {
		t.Fatalf("local_discovery must not relax global/NAT/STUN lockdown: %+v", doc.Options)
	}
	if !slices.Equal(doc.Options.GlobalAnnounceServers, []string{""}) || !slices.Equal(doc.Options.StunServers, []string{""}) {
		t.Fatalf("expected explicit empty globalAnnounceServer/stunServer: %+v", doc.Options)
	}

	wantRelayURI := "relay://relay.example.com:22067/?id=" + relayID.String()
	devByName := make(map[string]xmlDevice, len(doc.Devices))
	for _, d := range doc.Devices {
		devByName[d.Name] = d
	}

	wantAddrs := map[string][]string{
		"relay-only":         {wantRelayURI, "dynamic"},
		"endpoint-and-relay": {"tcp://10.10.0.2:22000", wantRelayURI, "dynamic"},
		"endpoint-only":      {"tcp://vps.example.com:22000", "dynamic"},
		"roaming":            {"dynamic"},
	}
	for name, want := range wantAddrs {
		if got := devByName[name].Addresses; !slices.Equal(got, want) {
			t.Fatalf("peer %q addresses = %v, want %v", name, got, want)
		}
	}
}

func TestRenderMinDiskFreeZeroNormalizesPercentUnit(t *testing.T) {
	localID := testID("min-disk-zero")
	cfg, err := config.ParseNode([]byte(`
kind: node
identity: /var/lib/syncd/identity
data_dir: /var/lib/syncd/data
folders:
  notes:
    path: /srv/notes
    min_disk_free: "0"
`))
	if err != nil {
		t.Fatalf("ParseNode failed: %v", err)
	}
	rendered, err := Render(cfg, Options{LocalDeviceID: localID})
	if err != nil {
		t.Fatalf("Render failed: %v", err)
	}
	doc := decodeWithSyncthingDefaults(t, rendered)
	if len(doc.Folders) != 1 || doc.Folders[0].MinDiskFree.Value != 0 || doc.Folders[0].MinDiskFree.Unit != "%" {
		t.Fatalf("minDiskFree got %+v, want {Value:0 Unit:%%}", doc.Folders[0].MinDiskFree)
	}
	if !strings.Contains(string(rendered), `<minDiskFree unit="%">0</minDiskFree>`) {
		t.Fatalf("rendered XML missing normalized minDiskFree:\n%s", string(rendered))
	}
}

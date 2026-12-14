package runtime

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MagicNeko-Project/syncd/internal/compiler"
	"github.com/MagicNeko-Project/syncd/internal/config"
	"github.com/MagicNeko-Project/syncd/internal/identity"
)

const (
	managedIgnoreHeader = "// Managed by " + config.AppName + "; do not edit manually.\n"
	stignoreFilename    = ".stignore"
	stfolderMarker      = ".stfolder"
	configXMLFilename   = "config.xml"
)

// PreparedRuntime holds the materialized ephemeral runtime paths and credentials.
type PreparedRuntime struct {
	LocalDeviceID identity.DeviceID
	RuntimeDir    string
	ConfigXMLPath string
	APIKeyPath    string
	APIKey        string
}

// ExecSpec describes the exact process replacement parameters for execve(2).
type ExecSpec struct {
	Binary string
	Argv   []string
	Env    []string
}

// FolderInitResult summarizes actions taken by InitFolders for one folder.
type FolderInitResult struct {
	FolderID      string
	Path          string
	CreatedDir    bool
	CreatedMarker bool
	UpdatedIgnore bool
}

type runtimePlan struct {
	localID       identity.DeviceID
	cleanRuntime  string
	cleanIdentity string
	cleanData     string
	configXMLPath string
	apiKeyPath    string
	renderedXML   []byte
	mounted       map[string]bool
}

// PlanRuntime validates identity, secrets, XML rendering, and folder mount status
// completely in memory without creating directories or writing any files.
func PlanRuntime(cfg config.NodeConfig, runtimeDir string, warn io.Writer) (PreparedRuntime, error) {
	plan, err := buildRuntimePlan(cfg, runtimeDir, warn)
	if err != nil {
		return PreparedRuntime{}, err
	}
	return PreparedRuntime{
		LocalDeviceID: plan.localID,
		RuntimeDir:    plan.cleanRuntime,
		ConfigXMLPath: plan.configXMLPath,
		APIKeyPath:    plan.apiKeyPath,
	}, nil
}

// PrepareRuntime validates identity and secrets, materializes the ephemeral
// Syncthing --config directory (config.xml + identity symlinks + optional API key),
// and reconciles managed .stignore files only on mounted folders with .stfolder.
func PrepareRuntime(cfg config.NodeConfig, runtimeDir string, warn io.Writer) (PreparedRuntime, error) {
	plan, err := buildRuntimePlan(cfg, runtimeDir, warn)
	if err != nil {
		return PreparedRuntime{}, err
	}

	if err := os.MkdirAll(plan.cleanRuntime, 0o700); err != nil {
		return PreparedRuntime{}, fmt.Errorf("create runtime directory %q: %w", plan.cleanRuntime, err)
	}
	if err := os.Chmod(plan.cleanRuntime, 0o700); err != nil {
		return PreparedRuntime{}, fmt.Errorf("harden runtime directory permissions %q: %w", plan.cleanRuntime, err)
	}
	if err := os.MkdirAll(plan.cleanData, 0o700); err != nil {
		return PreparedRuntime{}, fmt.Errorf("create data directory %q: %w", plan.cleanData, err)
	}

	for _, name := range []string{identity.CertFilename, identity.KeyFilename} {
		target := filepath.Join(plan.cleanIdentity, name)
		link := filepath.Join(plan.cleanRuntime, name)
		if err := ensureSymlink(target, link); err != nil {
			return PreparedRuntime{}, fmt.Errorf("symlink %s into runtime directory: %w", name, err)
		}
	}

	if err := writeFileAtomic(plan.configXMLPath, plan.renderedXML, 0o600); err != nil {
		return PreparedRuntime{}, fmt.Errorf("write %q: %w", plan.configXMLPath, err)
	}

	var apiKey string
	if controlSock := cfg.ControlSocketPath(); controlSock != "" {
		socketDir := filepath.Dir(controlSock)
		if err := os.MkdirAll(socketDir, 0o700); err != nil {
			return PreparedRuntime{}, fmt.Errorf("create control.socket parent directory %q: %w", socketDir, err)
		}
		apiKey, err = generateRandomHex(32)
		if err != nil {
			return PreparedRuntime{}, fmt.Errorf("generate ephemeral API key: %w", err)
		}
		if err := writeFileAtomic(plan.apiKeyPath, []byte(apiKey+"\n"), 0o600); err != nil {
			return PreparedRuntime{}, fmt.Errorf("write API key %q: %w", plan.apiKeyPath, err)
		}
	}

	for _, folderID := range sortedFolderIDs(cfg.Folders) {
		if !plan.mounted[folderID] {
			continue
		}
		folder := cfg.Folders[folderID]
		if _, err := reconcileStignore(folder.Path, folder.Ignore); err != nil {
			return PreparedRuntime{}, fmt.Errorf("reconcile .stignore for folder %q (%s): %w", folderID, folder.Path, err)
		}
	}

	return PreparedRuntime{
		LocalDeviceID: plan.localID,
		RuntimeDir:    plan.cleanRuntime,
		ConfigXMLPath: plan.configXMLPath,
		APIKeyPath:    plan.apiKeyPath,
		APIKey:        apiKey,
	}, nil
}

func buildRuntimePlan(cfg config.NodeConfig, runtimeDir string, warn io.Writer) (runtimePlan, error) {
	if err := cfg.ValidateRuntimeDir(runtimeDir); err != nil {
		return runtimePlan{}, err
	}
	cleanRuntime := filepath.Clean(runtimeDir)
	cleanIdentity := filepath.Clean(cfg.Identity)
	cleanData := filepath.Clean(cfg.DataDir)
	if config.PathsOverlap(cleanIdentity, cleanData) {
		return runtimePlan{}, fmt.Errorf("identity %q and data_dir %q must be distinct directories and must not overlap", cleanIdentity, cleanData)
	}

	localID, err := identity.LoadKeyPairDeviceID(cleanIdentity)
	if err != nil {
		return runtimePlan{}, fmt.Errorf("verify local identity (run `%s init` first): %w", config.AppName, err)
	}

	secrets, err := cfg.LoadSecrets()
	if err != nil {
		return runtimePlan{}, err
	}

	renderedXML, err := compiler.Render(cfg, compiler.Options{
		LocalDeviceID: localID,
		Secrets:       secrets,
		RedactSecrets: false,
	})
	if err != nil {
		return runtimePlan{}, err
	}

	mountedMap := make(map[string]bool, len(cfg.Folders))
	for _, folderID := range sortedFolderIDs(cfg.Folders) {
		folder := cfg.Folders[folderID]
		mounted, reason, err := checkFolderMounted(folder.Path)
		if err != nil {
			return runtimePlan{}, fmt.Errorf("inspect folder %q (%s): %w", folderID, folder.Path, err)
		}
		mountedMap[folderID] = mounted
		if !mounted {
			if warn != nil {
				fmt.Fprintf(warn, "warning: skipping .stignore reconciliation for folder %q (%s): %s\n", folderID, folder.Path, reason)
			}
			continue
		}
		if _, _, err := readStignoreForReconcile(folder.Path, folder.Ignore); err != nil {
			return runtimePlan{}, fmt.Errorf("reconcile .stignore for folder %q (%s): %w", folderID, folder.Path, err)
		}
	}

	var apiKeyPath string
	if controlSock := cfg.ControlSocketPath(); controlSock != "" {
		apiKeyPath = config.APIKeyPath(controlSock)
	}

	return runtimePlan{
		localID:       localID,
		cleanRuntime:  cleanRuntime,
		cleanIdentity: cleanIdentity,
		cleanData:     cleanData,
		configXMLPath: filepath.Join(cleanRuntime, configXMLFilename),
		apiKeyPath:    apiKeyPath,
		renderedXML:   renderedXML,
		mounted:       mountedMap,
	}, nil
}

// InitFolders explicitly creates missing folder root directories and Syncthing-compatible
// .stfolder markers, then reconciles managed .stignore files.
func InitFolders(cfg config.NodeConfig) ([]FolderInitResult, error) {
	ids := sortedFolderIDs(cfg.Folders)

	// Preflight all existing folder paths before mutating disk so unmanaged .stignore
	// files or non-directory paths fail closed without creating partial state.
	for _, id := range ids {
		folder := cfg.Folders[id]
		folderPath := filepath.Clean(folder.Path)
		info, err := os.Stat(folderPath)
		switch {
		case errors.Is(err, os.ErrNotExist):
			continue
		case err != nil:
			return nil, fmt.Errorf("stat folder %q directory %q: %w", id, folderPath, err)
		case !info.IsDir():
			return nil, fmt.Errorf("folder %q path %q exists and is not a directory", id, folderPath)
		}
		if _, _, err := readStignoreForReconcile(folderPath, folder.Ignore); err != nil {
			return nil, fmt.Errorf("reconcile .stignore for folder %q: %w", id, err)
		}
	}

	results := make([]FolderInitResult, 0, len(ids))

	for _, id := range ids {
		folder := cfg.Folders[id]
		folderPath := filepath.Clean(folder.Path)
		res := FolderInitResult{
			FolderID: id,
			Path:     folderPath,
		}

		info, err := os.Stat(folderPath)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if mkErr := os.MkdirAll(folderPath, 0o755); mkErr != nil {
				return nil, fmt.Errorf("create folder %q directory %q: %w", id, folderPath, mkErr)
			}
			res.CreatedDir = true
		case err != nil:
			return nil, fmt.Errorf("stat folder %q directory %q: %w", id, folderPath, err)
		case !info.IsDir():
			return nil, fmt.Errorf("folder %q path %q exists and is not a directory", id, folderPath)
		}

		markerPath := filepath.Join(folderPath, stfolderMarker)
		if _, err := os.Stat(markerPath); errors.Is(err, os.ErrNotExist) {
			if err := createSyncthingMarker(folderPath, id); err != nil {
				return nil, fmt.Errorf("create %s marker for folder %q: %w", stfolderMarker, id, err)
			}
			res.CreatedMarker = true
		} else if err != nil {
			return nil, fmt.Errorf("stat %s marker for folder %q: %w", stfolderMarker, id, err)
		}

		updated, err := reconcileStignore(folderPath, folder.Ignore)
		if err != nil {
			return nil, fmt.Errorf("reconcile .stignore for folder %q: %w", id, err)
		}
		res.UpdatedIgnore = updated
		results = append(results, res)
	}

	return results, nil
}

// BuildSyncthingExec constructs the exact binary path, argv, and sanitized environment
// for replacing the wrapper process with `syncthing serve`.
func BuildSyncthingExec(cfg config.NodeConfig, prepared PreparedRuntime, baseEnv []string) (ExecSpec, error) {
	bin := strings.TrimSpace(cfg.Binary)
	if bin == "" {
		bin = config.DefaultSyncthingBin
	}
	binPath, err := exec.LookPath(bin)
	if err != nil {
		return ExecSpec{}, fmt.Errorf("locate syncthing binary %q: %w", bin, err)
	}

	argv := []string{
		bin,
		"serve",
		"--config=" + prepared.RuntimeDir,
		"--data=" + filepath.Clean(cfg.DataDir),
		"--no-browser",
		"--no-restart",
		"--no-upgrade",
		"--logfile=-",
	}

	env := sanitizeSyncthingEnv(baseEnv)
	env = append(env, "STNOUPGRADE=1", "STLOGFILE=-", "STNOPORTPROBING=1")
	if prepared.APIKey != "" {
		env = append(env, "STGUIAPIKEY="+prepared.APIKey)
	}

	return ExecSpec{
		Binary: binPath,
		Argv:   argv,
		Env:    env,
	}, nil
}

// BuildRelayExec verifies relay identity, reads any configured token_file, and constructs
// the locked-down private strelaysrv ExecSpec along with the verified relay Device ID.
func BuildRelayExec(cfg config.RelayConfig, baseEnv []string) (ExecSpec, identity.DeviceID, error) {
	cleanIdentity := filepath.Clean(cfg.Identity)
	relayID, err := identity.LoadKeyPairDeviceID(cleanIdentity)
	if err != nil {
		return ExecSpec{}, identity.EmptyDeviceID, fmt.Errorf("verify relay identity in %q (run `%s init --kind relay --dir %s` first): %w", cleanIdentity, config.AppName, cleanIdentity, err)
	}

	bin := strings.TrimSpace(cfg.Binary)
	if bin == "" {
		bin = config.DefaultStrelaysrvBin
	}
	binPath, err := exec.LookPath(bin)
	if err != nil {
		return ExecSpec{}, identity.EmptyDeviceID, fmt.Errorf("locate strelaysrv binary %q: %w", bin, err)
	}

	argv := []string{
		bin,
		"-keys=" + cleanIdentity,
		"-listen=" + cfg.Listen,
		"-protocol=" + cfg.Protocol,
		"-pools=",
		"-status-srv=",
		"-nat=false",
	}

	if cfg.ExtAddress != "" {
		argv = append(argv, "-ext-address="+cfg.ExtAddress)
	}
	if cfg.TokenFile != "" {
		token, err := config.ReadSecretFile(cfg.TokenFile)
		if err != nil {
			return ExecSpec{}, identity.EmptyDeviceID, fmt.Errorf("token_file: %w", err)
		}
		argv = append(argv, "-token="+token)
	}
	if cfg.Limits.PerSession != "" {
		bps, err := config.ParseByteRate(cfg.Limits.PerSession)
		if err != nil {
			return ExecSpec{}, identity.EmptyDeviceID, fmt.Errorf("limits.per_session: %w", err)
		}
		argv = append(argv, "-per-session-rate="+strconv.FormatInt(bps, 10))
	}
	if cfg.Limits.Global != "" {
		bps, err := config.ParseByteRate(cfg.Limits.Global)
		if err != nil {
			return ExecSpec{}, identity.EmptyDeviceID, fmt.Errorf("limits.global: %w", err)
		}
		argv = append(argv, "-global-rate="+strconv.FormatInt(bps, 10))
	}
	if cfg.NetworkTimeout != nil {
		argv = append(argv, "-network-timeout="+cfg.NetworkTimeout.Std().String())
	}
	if cfg.PingInterval != nil {
		argv = append(argv, "-ping-interval="+cfg.PingInterval.Std().String())
	}
	if cfg.MessageTimeout != nil {
		argv = append(argv, "-message-timeout="+cfg.MessageTimeout.Std().String())
	}
	if cfg.Debug {
		argv = append(argv, "-debug")
	}

	env := slices.Clone(baseEnv)
	return ExecSpec{
		Binary: binPath,
		Argv:   argv,
		Env:    env,
	}, relayID, nil
}

// RedactedArgv returns a copy of argv safe for logging or --dry-run output.
func RedactedArgv(argv []string) []string {
	out := make([]string, len(argv))
	for i, arg := range argv {
		if strings.HasPrefix(arg, "-token=") {
			out[i] = "-token=REDACTED"
		} else {
			out[i] = arg
		}
	}
	return out
}

func sanitizeSyncthingEnv(baseEnv []string) []string {
	blocked := map[string]struct{}{
		"STCONFDIR":          {},
		"STDATADIR":          {},
		"STHOMEDIR":          {},
		"STGUIADDRESS":       {},
		"STGUIAPIKEY":        {},
		"STNOUPGRADE":        {},
		"STLOGFILE":          {},
		"STNOBROWSER":        {},
		"STNORESTART":        {},
		"STNOPORTPROBING":    {},
		"STPAUSED":           {},
		"STUNPAUSED":         {},
		"STPROFILER":         {},
		"STMONITORED":        {},
		"STRESTART":          {},
		"STALLOWNEWERCONFIG": {},
		"STAUDIT":            {},
		"STAUDITFILE":        {},
		"STGUIASSETS":        {},
	}
	out := make([]string, 0, len(baseEnv)+4)
	for _, kv := range baseEnv {
		key, _, hasEq := strings.Cut(kv, "=")
		if hasEq {
			if _, drop := blocked[key]; drop {
				continue
			}
		}
		out = append(out, kv)
	}
	return out
}

func checkFolderMounted(folderPath string) (mounted bool, reason string, err error) {
	info, err := os.Stat(folderPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, "folder path does not exist", nil
		}
		return false, "", err
	}
	if !info.IsDir() {
		return false, "folder path is not a directory", nil
	}

	markerPath := filepath.Join(folderPath, stfolderMarker)
	if _, err := os.Stat(markerPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, ".stfolder marker is missing", nil
		}
		return false, "", err
	}
	return true, "", nil
}

func readStignoreForReconcile(folderPath string, patterns []string) (existing []byte, existed bool, err error) {
	ignorePath := filepath.Join(folderPath, stignoreFilename)
	info, err := os.Lstat(ignorePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if len(patterns) > 0 {
			return nil, true, fmt.Errorf("refusing to overwrite unmanaged symlink %s; merge its patterns into YAML ignore and remove the symlink", ignorePath)
		}
		return nil, true, nil
	}
	existing, err = os.ReadFile(ignorePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if len(patterns) > 0 && !bytes.HasPrefix(existing, []byte(managedIgnoreHeader)) && len(bytes.TrimSpace(existing)) > 0 {
		return nil, true, fmt.Errorf("refusing to overwrite unmanaged %s (missing managed header); merge its patterns into YAML ignore and remove the file", ignorePath)
	}
	return existing, true, nil
}

func reconcileStignore(folderPath string, patterns []string) (bool, error) {
	ignorePath := filepath.Join(folderPath, stignoreFilename)
	existing, existed, err := readStignoreForReconcile(folderPath, patterns)
	if err != nil {
		return false, err
	}

	if len(patterns) == 0 {
		if existed && bytes.HasPrefix(existing, []byte(managedIgnoreHeader)) {
			if err := os.Remove(ignorePath); err != nil {
				return false, err
			}
			return true, nil
		}
		return false, nil
	}

	var buf bytes.Buffer
	buf.WriteString(managedIgnoreHeader)
	for _, pat := range patterns {
		buf.WriteString(pat)
		buf.WriteByte('\n')
	}
	desired := buf.Bytes()

	if existed && bytes.Equal(existing, desired) {
		return false, nil
	}
	if err := writeFileAtomic(ignorePath, desired, 0o644); err != nil {
		return false, err
	}
	return true, nil
}

func createSyncthingMarker(folderPath, folderID string) error {
	markerDir := filepath.Join(folderPath, stfolderMarker)
	if err := os.Mkdir(markerDir, 0o755); err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(folderID))
	metaName := fmt.Sprintf("syncthing-folder-%x.txt", sum[:3])
	var buf bytes.Buffer
	buf.WriteString("# This directory is a Syncthing folder marker.\n# Do not delete.\n\n")
	fmt.Fprintf(&buf, "folderID: %s\n", folderID)
	fmt.Fprintf(&buf, "created: %s\n", time.Now().UTC().Format(time.RFC3339))
	return writeFileAtomic(filepath.Join(markerDir, metaName), buf.Bytes(), 0o644)
}

func ensureSymlink(target, linkPath string) error {
	if existing, err := os.Readlink(linkPath); err == nil && existing == target {
		return nil
	}
	dir := filepath.Dir(linkPath)
	suffix, err := generateRandomHex(8)
	if err != nil {
		return err
	}
	tmpLink := filepath.Join(dir, "."+config.AppName+"-link-"+suffix)
	if err := os.Symlink(target, tmpLink); err != nil {
		return err
	}
	if err := os.Rename(tmpLink, linkPath); err != nil {
		_ = os.Remove(tmpLink)
		return err
	}
	return nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+config.AppName+"-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func generateRandomHex(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func sortedFolderIDs(folders map[string]config.FolderConfig) []string {
	ids := make([]string, 0, len(folders))
	for id := range folders {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

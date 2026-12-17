package kegcli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Config stores persistent keg preferences. Credentials (tokens) live in a
// separate 0600 credentials file managed by internal/kegauth.
type Config struct {
	DefaultMount     string   `json:"default_mount,omitempty"`
	Router           string   `json:"router,omitempty"`
	Issuer           string   `json:"issuer,omitempty"`
	ClientID         string   `json:"client_id,omitempty"`
	ClientSecret     string   `json:"client_secret,omitempty"`
	Audience         string   `json:"audience,omitempty"`
	Scopes           []string `json:"scopes,omitempty"`
	UseExternalAddrs bool     `json:"use_external_addrs,omitempty"`
	Include          []string `json:"include,omitempty"`
	Exclude          []string `json:"exclude,omitempty"`
}

// MountRecord describes one per-user MonoFS mount launched by keg init.
type MountRecord struct {
	Path         string    `json:"path"`
	Router       string    `json:"router,omitempty"`
	Overlay      string    `json:"overlay,omitempty"`
	Socket       string    `json:"socket,omitempty"`
	PID          int       `json:"pid,omitempty"`
	ClientBinary string    `json:"client_binary,omitempty"`
	LogFile      string    `json:"log_file,omitempty"`
	StartedAt    time.Time `json:"started_at,omitempty"`
}

// MountRegistry is the persisted set of mounts managed by keg.
type MountRegistry struct {
	Mounts       []MountRecord `json:"mounts"`
	DefaultMount string        `json:"default_mount,omitempty"`
}

// ConfigDir returns the keg configuration directory.
func ConfigDir() (string, error) {
	if dir := strings.TrimSpace(os.Getenv("KEG_CONFIG_DIR")); dir != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return "", err
		}
		return abs, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve config directory: %w", err)
	}
	return filepath.Join(dir, "keg"), nil
}

// ConfigPath returns the keg config.json path.
func ConfigPath() (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// CredentialsPath returns the path to the SSO credentials file.
func CredentialsPath() (string, error) {
	if path := strings.TrimSpace(os.Getenv("KEG_CREDENTIALS_FILE")); path != "" {
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		return abs, nil
	}
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "credentials.json"), nil
}

// MountsPath returns the mount registry path.
func MountsPath() (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "mounts.json"), nil
}

// StateRoot returns the directory holding per-mount runtime state.
func StateRoot() (string, error) {
	if root := strings.TrimSpace(os.Getenv("KEG_STATE_DIR")); root != "" {
		abs, err := filepath.Abs(root)
		if err != nil {
			return "", err
		}
		return abs, nil
	}
	base := strings.TrimSpace(os.Getenv("XDG_STATE_HOME"))
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "keg", "mounts"), nil
}

// MountStateDir returns the isolated state directory for a mount path.
func MountStateDir(mountPath string) (string, error) {
	root, err := StateRoot()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(mountPath))
	return filepath.Join(root, hex.EncodeToString(sum[:6])), nil
}

// NormalizePath returns a clean absolute path.
func NormalizePath(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("path is empty")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

// CanonicalPath resolves symlinks when possible, falling back to the cleaned
// absolute path for paths that do not exist yet.
func CanonicalPath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	return abs
}

// LoadConfig reads config.json, returning defaults when the file is absent.
func LoadConfig() (*Config, error) {
	path, err := ConfigPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &Config{}, nil
		}
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("decode config %s: %w", path, err)
	}
	return &cfg, nil
}

// SaveConfig atomically writes config.json.
func SaveConfig(cfg *Config) error {
	path, err := ConfigPath()
	if err != nil {
		return err
	}
	return writeJSONAtomic(path, cfg)
}

// LoadMounts reads mounts.json, returning an empty registry when absent.
func LoadMounts() (*MountRegistry, error) {
	path, err := MountsPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &MountRegistry{}, nil
		}
		return nil, fmt.Errorf("read mount registry: %w", err)
	}
	var reg MountRegistry
	if err := json.Unmarshal(data, &reg); err != nil {
		return nil, fmt.Errorf("decode mount registry %s: %w", path, err)
	}
	return &reg, nil
}

// SaveMounts atomically writes mounts.json.
func SaveMounts(reg *MountRegistry) error {
	path, err := MountsPath()
	if err != nil {
		return err
	}
	return writeJSONAtomic(path, reg)
}

// withMountRegistryLock executes fn while holding an exclusive lock on the
// mount registry.
func withMountRegistryLock(fn func() error) error {
	dir, err := ConfigDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	lockPath := filepath.Join(dir, "mounts.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open mount lock: %w", err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock mount registry: %w", err)
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}

// UpdateMounts applies fn to the registry under the registry lock and saves
// the result.
func UpdateMounts(fn func(*MountRegistry) error) error {
	return withMountRegistryLock(func() error {
		reg, err := LoadMounts()
		if err != nil {
			return err
		}
		if err := fn(reg); err != nil {
			return err
		}
		return SaveMounts(reg)
	})
}

func writeJSONAtomic(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("install %s: %w", path, err)
	}
	return nil
}

// FindMountByPath returns the record matching path (comparing canonical paths).
func (r *MountRegistry) FindMountByPath(path string) *MountRecord {
	want := CanonicalPath(path)
	for i := range r.Mounts {
		if CanonicalPath(r.Mounts[i].Path) == want {
			return &r.Mounts[i]
		}
	}
	return nil
}

// FindMountByPrefix returns the mount whose path is the longest ancestor of
// dir.
func (r *MountRegistry) FindMountByPrefix(dir string) *MountRecord {
	dir = CanonicalPath(dir)
	var best *MountRecord
	bestLen := -1
	for i := range r.Mounts {
		mp := CanonicalPath(r.Mounts[i].Path)
		if dir != mp && !strings.HasPrefix(dir, mp+string(filepath.Separator)) {
			continue
		}
		if len(mp) > bestLen {
			bestLen = len(mp)
			best = &r.Mounts[i]
		}
	}
	return best
}

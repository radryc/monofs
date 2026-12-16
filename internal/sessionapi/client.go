package sessionapi

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// DefaultSocketTimeout is used for ordinary session requests.
	DefaultSocketTimeout = 30 * time.Second
	// PushSocketTimeout is used for long-running requests such as commit,
	// push, pull, blob uploads, and large file reads/writes.
	PushSocketTimeout = 10 * time.Minute
)

// Client talks to a running monoFS client session socket.
type Client struct {
	SocketPath string
}

// DefaultSocketPath resolves the session socket using the environment
// conventions shared with monofs-session.
func DefaultSocketPath() string {
	overlayDir := firstNonEmpty(
		os.Getenv("KEG_SOCKET"),
	)
	if strings.HasPrefix(overlayDir, "/") && strings.HasSuffix(overlayDir, ".sock") {
		return overlayDir
	}
	overlayDir = firstNonEmpty(
		os.Getenv("MONOFS_OVERLAY_DIR"),
		os.Getenv("GITFS_OVERLAY_DIR"),
		os.Getenv("MONOFS_OVERLAY"),
	)
	if overlayDir != "" {
		return filepath.Join(overlayDir, "session.sock")
	}
	homeDir, _ := os.UserHomeDir()
	return filepath.Join(homeDir, ".monofs", "overlay", "session.sock")
}

// SocketTimeoutForAction returns the request deadline appropriate for action.
func SocketTimeoutForAction(action string) time.Duration {
	switch action {
	case "commit", "push", "push-blobs", "pull", "read", "write":
		return PushSocketTimeout
	default:
		return DefaultSocketTimeout
	}
}

// SendCommand sends a request with only the action field populated.
func (c *Client) SendCommand(action string) (*SessionResponse, error) {
	return c.SendRequest(SessionRequest{Action: action})
}

// SendRequest sends req to the session socket and decodes the response.
func (c *Client) SendRequest(req SessionRequest) (*SessionResponse, error) {
	if strings.TrimSpace(c.SocketPath) == "" {
		return nil, fmt.Errorf("session socket path is empty")
	}
	if _, err := os.Stat(c.SocketPath); os.IsNotExist(err) {
		return nil, fmt.Errorf("session socket not found at %s (is monofs-client running with --writable? run 'keg init <path>' or set KEG_SOCKET/MONOFS_OVERLAY_DIR)", c.SocketPath)
	}
	conn, err := net.Dial("unix", c.SocketPath)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to session socket: %w", err)
	}
	defer conn.Close()

	if err := conn.SetDeadline(time.Now().Add(SocketTimeoutForAction(req.Action))); err != nil {
		return nil, fmt.Errorf("set session deadline: %w", err)
	}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	var resp SessionResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}
	return &resp, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

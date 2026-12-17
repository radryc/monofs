package kegcli

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

func stdinIsTerminal() bool {
	info, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func stripCommitComments(content string) string {
	lines := strings.Split(content, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// promptCommitMessage opens the user's editor on a temporary commit message
// template and returns the cleaned message. It is only used when stdin is a
// TTY and no -m/--message was supplied.
func promptCommitMessage(out, errOut io.Writer) (string, error) {
	editor := firstEnv("KEG_EDITOR", "GIT_EDITOR", "VISUAL", "EDITOR")
	if editor == "" {
		editor = "vi"
	}
	f, err := os.CreateTemp("", "keg-COMMIT_EDITMSG-*")
	if err != nil {
		return "", fmt.Errorf("create commit message file: %w", err)
	}
	path := f.Name()
	defer os.Remove(path)
	template := "\n# Please enter the commit message for your changes. Lines starting\n" +
		"# with '#' will be ignored, and an empty message aborts the commit.\n"
	if _, err := f.WriteString(template); err != nil {
		f.Close()
		return "", fmt.Errorf("write commit message file: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	parts := strings.Fields(editor)
	if len(parts) == 0 {
		return "", fmt.Errorf("editor command is empty")
	}
	args := append(parts[1:], path)
	cmd := exec.Command(parts[0], args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = out
	cmd.Stderr = errOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("editor %q failed: %w", editor, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read commit message: %w", err)
	}
	msg := stripCommitComments(string(data))
	if msg == "" {
		return "", fmt.Errorf("aborted: empty commit message")
	}
	return msg, nil
}

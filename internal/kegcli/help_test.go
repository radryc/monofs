package kegcli

import (
	"bytes"
	"strings"
	"testing"
)

func TestHelpGeneralAndPerCommand(t *testing.T) {
	var out, errOut bytes.Buffer
	if err := Run([]string{"help"}, &out, &errOut); err != nil {
		t.Fatalf("help: %v", err)
	}
	if !strings.Contains(out.String(), "keg help <command>") || !strings.Contains(out.String(), "Difference from monofs-session") {
		t.Fatalf("general help missing guidance: %s", out.String())
	}

	for _, args := range [][]string{
		{"help", "commit"},
		{"commit", "--help"},
		{"commit", "-h"},
	} {
		out.Reset()
		if err := Run(args, &out, &errOut); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		text := out.String()
		if !strings.Contains(text, "Usage:") || !strings.Contains(text, "keg commit") || !strings.Contains(text, "--amend") {
			t.Fatalf("%v help = %s", args, text)
		}
	}

	out.Reset()
	if err := Run([]string{"help", "shelve"}, &out, &errOut); err != nil {
		t.Fatalf("help shelve: %v", err)
	}
	if !strings.Contains(out.String(), "shelve list") || !strings.Contains(out.String(), "unshelve") {
		t.Fatalf("shelve help = %s", out.String())
	}

	if err := Run([]string{"help", "does-not-exist"}, &bytes.Buffer{}, &errOut); err == nil || !strings.Contains(err.Error(), "unknown help topic") {
		t.Fatalf("unknown help err = %v", err)
	}
}

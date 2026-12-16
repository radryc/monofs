package kegcli

import (
	"flag"
	"strings"
)

// parseInterspersed parses flags that may appear before or after positional
// arguments. The standard flag package stops at the first positional argument.
func parseInterspersed(fs *flag.FlagSet, args []string) error {
	ordered := make([]string, 0, len(args))
	positional := make([]string, 0, len(args))
	valueFlags := make(map[string]bool)
	fs.VisitAll(func(f *flag.Flag) {
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			return
		}
		valueFlags[f.Name] = true
	})
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			ordered = append(ordered, arg)
			name := strings.TrimLeft(arg, "-")
			if strings.Contains(name, "=") || name == "" {
				continue
			}
			if valueFlags[name] && i+1 < len(args) {
				ordered = append(ordered, args[i+1])
				i++
			}
			continue
		}
		positional = append(positional, arg)
	}
	return fs.Parse(append(ordered, positional...))
}

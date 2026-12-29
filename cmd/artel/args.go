package main

import "strings"

// shellQuote formats s as a single POSIX-safe shell argument using single
// quotes so shell metacharacters ($, `, \, ", newlines) are never expanded.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func shellQuoteArgs(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellQuote(a)
	}
	return strings.Join(quoted, " ")
}

func appendConnectionRecoveryFlags(flags []string, endpoint, tokenFile string) []string {
	if endpoint != "" {
		flags = append(flags, "--endpoint", shellQuote(endpoint))
	}
	if tokenFile != "" {
		flags = append(flags, "--token-file", shellQuote(tokenFile))
	}
	return flags
}

// reorderFlags allows both positional-first (e.g. `artel retry 1 --agent dev`)
// and flags-first syntax with Go's standard flag.FlagSet while preserving `--`
// as an explicit end-of-options marker for literal goal/comment text.
func reorderFlags(args []string, boolFlags, valueFlags map[string]bool) []string {
	flags := make([]string, 0, len(args))
	pos := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if len(a) > 1 && strings.HasPrefix(a, "-") {
			trimmed := strings.TrimLeft(a, "-")
			if name, _, hasEq := strings.Cut(trimmed, "="); hasEq {
				if boolFlags[name] || valueFlags[name] {
					flags = append(flags, a)
					continue
				}
			} else {
				if boolFlags[trimmed] {
					flags = append(flags, a)
					continue
				}
				if valueFlags[trimmed] {
					flags = append(flags, a)
					if i+1 < len(args) {
						i++
						flags = append(flags, args[i])
					}
					continue
				}
			}
			// Leave unknown flags in flags slice so flag.FlagSet.Parse rejects them cleanly.
			flags = append(flags, a)
			continue
		}
		pos = append(pos, a)
	}
	out := make([]string, 0, len(flags)+len(pos)+1)
	out = append(out, flags...)
	if len(pos) > 0 {
		out = append(out, "--")
		out = append(out, pos...)
	}
	return out
}

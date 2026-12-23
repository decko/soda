package main

import "strings"

// shellQuote returns value quoted for safe copy-paste into a POSIX shell
// command by wrapping it in single quotes and escaping embedded single quotes.
func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

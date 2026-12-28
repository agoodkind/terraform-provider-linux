package transport

import "strings"

// Quote returns value quoted so a POSIX shell reads it as a single word.
//
// Values with only shell-safe characters stay unchanged; other values are
// wrapped in single quotes with embedded single quotes escaped.
//
// Example input and output:
//
//	"hello world" -> "'hello world'"
func Quote(value string) string {
	if value == "" {
		return "''"
	}

	if strings.IndexFunc(value, needsQuoting) < 0 {
		return value
	}

	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

// Join quotes each argument with Quote and joins them with spaces.
//
// The result is safe to embed in a POSIX shell script as one command.
//
// Example input and output:
//
//	["echo", "hello world"] -> "echo 'hello world'"
func Join(args ...string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = Quote(arg)
	}

	return strings.Join(quoted, " ")
}

func needsQuoting(char rune) bool {
	switch {
	case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z', char >= '0' && char <= '9':
		return false
	}

	return !strings.ContainsRune("@%_-+:,./", char)
}

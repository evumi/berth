package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

// A Git access token never travels as a flag value (shell history, process listings). It
// comes from --token-env, from --token-file (- for stdin), or, with neither flag, from a
// hidden prompt on a terminal or from piped stdin.

// tokenMaxBytes bounds a token read from stdin or a file.
const tokenMaxBytes = 16 << 10

// defaultTokenSource makes "ask on the terminal or read stdin" the source of a command that
// takes a token when neither --token-file nor --token-env was given.
func (in *invocation) defaultTokenSource() {
	file, env := in.strs["token-file"], in.strs["token-env"]
	if file != nil && env != nil && *file == "" && *env == "" && in.spec.cmd.SecretInput {
		*file = "-"
	}
}

// readToken reads a token from a file, from piped stdin, or from a hidden prompt when "-"
// names a terminal.
func readToken(path string) (any, error) {
	var raw string
	switch {
	case path != "-":
		b, err := readValueFile(path)
		if err != nil {
			return nil, err
		}
		raw = b
	default:
		if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
			fmt.Fprint(os.Stderr, "Access token (input is hidden): ")
			b, err := term.ReadPassword(int(f.Fd()))
			fmt.Fprintln(os.Stderr)
			if err != nil {
				return nil, fmt.Errorf("reading the token: %w", err)
			}
			raw = string(b)
			break
		}
		b, err := io.ReadAll(io.LimitReader(stdin, tokenMaxBytes+1))
		if err != nil {
			return nil, err
		}
		raw = string(b)
	}
	return cleanToken(raw, "standard input or the file")
}

// readTokenEnv reads the token from the environment variable the flag names.
func readTokenEnv(name string) (any, error) {
	if name == "" || strings.ContainsAny(name, "= \t\r\n") {
		return nil, errors.New("--token-env takes the name of an environment variable")
	}
	return cleanToken(os.Getenv(name), "environment variable "+name)
}

func cleanToken(raw, from string) (any, error) {
	if len(raw) > tokenMaxBytes {
		return nil, errors.New("the token is longer than 16 KiB")
	}
	token := strings.TrimSpace(raw)
	if token == "" {
		return nil, fmt.Errorf("no access token in %s", from)
	}
	if strings.ContainsAny(token, "\r\n") {
		return nil, fmt.Errorf("the access token in %s spans several lines", from)
	}
	return token, nil
}

// tableRenderers show the answers of commands whose list sits under a named key, which the
// generic --table does not unwrap.
var tableRenderers = map[string]func([]byte, io.Writer) error{
	"git connections": printGitConnections,
	"git repos":       printGitRepos,
}

func printGitConnections(b []byte, out io.Writer) error {
	return printColumns(b, "connections", out, []string{"ID", "PROVIDER", "NAME", "ACCOUNT", "TOKEN", "EXPIRES", "STATUS", "SERVICES"},
		func(c map[string]any) []string {
			token := "-"
			if last4, _ := c["token_last4"].(string); last4 != "" {
				token = "••••" + sanitizeCell(last4)
			}
			status := cell(c["status"])
			if problem, _ := c["problem"].(string); problem != "" {
				status += ": " + problem
			}
			return []string{cell(c["id"]), cell(c["provider"]), cell(c["name"]), cell(c["account"]), token, cell(c["token_expires_at"]), sanitizeCell(status), cell(c["services"])}
		})
}

func printGitRepos(b []byte, out io.Writer) error {
	return printColumns(b, "repos", out, []string{"ID", "REPOSITORY", "BRANCH", "PRIVATE", "AUTO-DEPLOY"},
		func(r map[string]any) []string {
			auto := "yes"
			if admin, ok := r["can_admin"].(bool); ok && !admin {
				auto = "no (no webhook rights)"
			}
			return []string{cell(r["id"]), cell(r["full_name"]), cell(r["default_branch"]), cell(r["private"]), auto}
		})
}

// printColumns prints the objects under key of an answer as a table with fixed columns.
func printColumns(b []byte, key string, out io.Writer, header []string, row func(map[string]any) []string) error {
	var v map[string]any
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return printJSON(b, out)
	}
	items, ok := v[key].([]any)
	if !ok {
		return printTable(b, out)
	}
	if len(items) == 0 {
		_, err := fmt.Fprintln(out, "(no items)")
		return err
	}
	table := [][]string{header}
	widths := make([]int, len(header))
	for _, item := range items {
		obj, _ := item.(map[string]any)
		table = append(table, row(obj))
	}
	for _, line := range table {
		for i, c := range line {
			if n := len([]rune(c)); n > widths[i] {
				widths[i] = n
			}
		}
	}
	return writeTable(table, widths, out)
}

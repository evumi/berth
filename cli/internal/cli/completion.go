package cli

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/evumi/berth/cli/catalog"
)

const completionHelp = `Generate shell completion scripts:
  berth completion bash    Output bash completion script
  berth completion zsh     Output zsh completion script
  berth completion fish    Output fish completion script

Examples:
  source <(berth completion bash)
  berth completion zsh > "${fpath[1]}/_berth"
  berth completion fish > ~/.config/fish/completions/berth.fish
`

var builtinCommands = []struct{ name, desc string }{
	{"api", "Call a relative /api/v1 path"},
	{"backup", "Offline backup utilities"},
	{"ci", "Deploy this repository from GitHub, GitLab or Gitea CI"},
	{"completion", "Generate shell completions (bash, zsh, fish)"},
	{"help", "Show help for commands and groups"},
	{"link", "Link current directory to a Berth org/project/service"},
	{"login", "Sign in to a Berth panel"},
	{"logout", "Revoke CLI grant and sign out"},
	{"mcp", "Serve this panel to AI agents over MCP"},
	{"panel", "Manage saved panel defaults"},
	{"publish", "Publish a static directory, archive, or file"},
	{"self-update", "Install the latest signed CLI release"},
	{"sql", "Run SQL on a database service"},
	{"status", "Show parallel service status overview"},
	{"version", "Show CLI version"},
}

func completionCommand(args []string, out, errOut io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(out, completionHelp)
		return nil
	}
	if len(args) > 1 {
		return errors.New("usage: berth completion bash|zsh|fish")
	}
	switch args[0] {
	case "bash":
		return writeBashCompletion(out)
	case "zsh":
		return writeZshCompletion(out)
	case "fish":
		return writeFishCompletion(out)
	default:
		return fmt.Errorf("unsupported shell %q; choose bash, zsh, or fish", args[0])
	}
}

func catalogCompletionData() (groups []catalog.Group, subcommands map[string][]catalog.Command, singleWord []catalog.Command, topAliases []string) {
	groups = catalog.Groups()
	subcommands = map[string][]catalog.Command{}
	aliasSet := map[string]bool{}
	for _, c := range catalog.All() {
		if group, sub, hasSub := strings.Cut(c.Name, " "); hasSub && sub != "" {
			subcommands[group] = append(subcommands[group], c)
		} else {
			singleWord = append(singleWord, c)
		}
		for _, a := range c.Aliases {
			if !strings.Contains(a, " ") {
				aliasSet[a] = true
			}
		}
	}
	for g := range subcommands {
		sort.Slice(subcommands[g], func(i, j int) bool { return subcommands[g][i].Name < subcommands[g][j].Name })
	}
	sort.Slice(singleWord, func(i, j int) bool { return singleWord[i].Name < singleWord[j].Name })
	for a := range aliasSet {
		topAliases = append(topAliases, a)
	}
	sort.Strings(topAliases)
	return groups, subcommands, singleWord, topAliases
}

func writeBashCompletion(w io.Writer) error {
	groups, subcommands, singleWord, topAliases := catalogCompletionData()
	top := make([]string, 0, len(builtinCommands)+len(groups)+len(singleWord)+len(topAliases))
	seen := map[string]bool{}
	addTop := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			top = append(top, s)
		}
	}
	for _, b := range builtinCommands {
		addTop(b.name)
	}
	for _, g := range groups {
		addTop(g.Name)
	}
	for _, c := range singleWord {
		addTop(c.Name)
	}
	for _, a := range topAliases {
		addTop(a)
	}
	sort.Strings(top)

	var b strings.Builder
	b.WriteString("# bash completion for berth (generated)\n")
	b.WriteString("_berth_completions() {\n")
	b.WriteString("  local cur prev cmd\n")
	b.WriteString("  cur=\"${COMP_WORDS[COMP_CWORD]}\"\n")
	b.WriteString("  prev=\"${COMP_WORDS[COMP_CWORD-1]}\"\n")
	b.WriteString("  if [[ ${COMP_CWORD} -eq 1 ]]; then\n")
	fmt.Fprintf(&b, "    COMPREPLY=( $(compgen -W %q -- \"${cur}\") )\n", strings.Join(top, " "))
	b.WriteString("    return 0\n")
	b.WriteString("  fi\n")
	b.WriteString("  cmd=\"${COMP_WORDS[1]}\"\n")
	b.WriteString("  if [[ ${COMP_CWORD} -eq 2 ]]; then\n")
	b.WriteString("    case \"${cmd}\" in\n")
	b.WriteString("      completion) COMPREPLY=( $(compgen -W \"bash zsh fish\" -- \"${cur}\") ); return 0 ;;\n")
	b.WriteString("      panel) COMPREPLY=( $(compgen -W \"list current use\" -- \"${cur}\") ); return 0 ;;\n")
	b.WriteString("      ci) COMPREPLY=( $(compgen -W \"setup\" -- \"${cur}\") ); return 0 ;;\n")
	b.WriteString("      backup) COMPREPLY=( $(compgen -W \"decrypt\" -- \"${cur}\") ); return 0 ;;\n")
	for _, g := range groups {
		subs := subcommands[g.Name]
		if len(subs) == 0 {
			continue
		}
		names := make([]string, 0, len(subs))
		for _, c := range subs {
			_, verb, _ := strings.Cut(c.Name, " ")
			names = append(names, verb)
		}
		fmt.Fprintf(&b, "      %s) COMPREPLY=( $(compgen -W %q -- \"${cur}\") ); return 0 ;;\n", g.Name, strings.Join(names, " "))
	}
	b.WriteString("    esac\n")
	b.WriteString("  fi\n")
	b.WriteString("  if [[ \"${cur}\" == -* ]]; then\n")
	b.WriteString("    COMPREPLY=( $(compgen -W \"--panel --config-dir --org --project --service --env --table --json --wait --help\" -- \"${cur}\") )\n")
	b.WriteString("  fi\n")
	b.WriteString("}\n")
	b.WriteString("complete -F _berth_completions berth\n")
	_, err := io.WriteString(w, b.String())
	return err
}

func zshEscape(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "'", "'\\''")
	s = strings.ReplaceAll(s, ":", "\\:")
	return s
}

func writeZshCompletion(w io.Writer) error {
	groups, subcommands, singleWord, _ := catalogCompletionData()
	var b strings.Builder
	b.WriteString("#compdef berth\n\n")
	b.WriteString("_berth() {\n")
	b.WriteString("  local -a commands\n")
	b.WriteString("  if (( CURRENT == 2 )); then\n")
	b.WriteString("    commands=(\n")
	seen := map[string]bool{}
	for _, bc := range builtinCommands {
		seen[bc.name] = true
		fmt.Fprintf(&b, "      '%s:%s'\n", bc.name, zshEscape(bc.desc))
	}
	for _, g := range groups {
		if seen[g.Name] {
			continue
		}
		seen[g.Name] = true
		fmt.Fprintf(&b, "      '%s:%s'\n", g.Name, zshEscape(g.Use))
	}
	for _, c := range singleWord {
		if seen[c.Name] {
			continue
		}
		seen[c.Name] = true
		fmt.Fprintf(&b, "      '%s:%s'\n", c.Name, zshEscape(c.Use))
	}
	b.WriteString("    )\n")
	b.WriteString("    _describe -t commands 'berth command' commands\n")
	b.WriteString("    return\n")
	b.WriteString("  fi\n")
	b.WriteString("  if (( CURRENT == 3 )); then\n")
	b.WriteString("    local -a subcmds\n")
	b.WriteString("    case \"${words[2]}\" in\n")
	b.WriteString("      completion) subcmds=('bash:Bash completion' 'zsh:Zsh completion' 'fish:Fish completion') ;;\n")
	b.WriteString("      panel) subcmds=('list:List saved panels' 'current:Show default panel' 'use:Set default panel') ;;\n")
	b.WriteString("      ci) subcmds=('setup:Write the CI pipeline and connect it to a service') ;;\n")
	b.WriteString("      backup) subcmds=('decrypt:Decrypt a Berth backup archive') ;;\n")
	for _, g := range groups {
		subs := subcommands[g.Name]
		if len(subs) == 0 {
			continue
		}
		fmt.Fprintf(&b, "      %s)\n        subcmds=(\n", g.Name)
		for _, c := range subs {
			_, verb, _ := strings.Cut(c.Name, " ")
			fmt.Fprintf(&b, "          '%s:%s'\n", verb, zshEscape(c.Use))
		}
		b.WriteString("        )\n        ;;\n")
	}
	b.WriteString("    esac\n")
	b.WriteString("    (( ${#subcmds} )) && _describe -t subcmds 'subcommand' subcmds\n")
	b.WriteString("  fi\n")
	b.WriteString("}\n")
	b.WriteString("compdef _berth berth\n")
	_, err := io.WriteString(w, b.String())
	return err
}

func fishEscape(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "'", "\\'")
	return s
}

func writeFishCompletion(w io.Writer) error {
	groups, subcommands, singleWord, _ := catalogCompletionData()
	var b strings.Builder
	b.WriteString("# fish completion for berth (generated)\n")
	seen := map[string]bool{}
	for _, bc := range builtinCommands {
		seen[bc.name] = true
		fmt.Fprintf(&b, "complete -c berth -n '__fish_use_subcommand' -a '%s' -d '%s'\n", bc.name, fishEscape(bc.desc))
	}
	for _, g := range groups {
		if seen[g.Name] {
			continue
		}
		seen[g.Name] = true
		fmt.Fprintf(&b, "complete -c berth -n '__fish_use_subcommand' -a '%s' -d '%s'\n", g.Name, fishEscape(g.Use))
	}
	for _, c := range singleWord {
		if seen[c.Name] {
			continue
		}
		seen[c.Name] = true
		fmt.Fprintf(&b, "complete -c berth -n '__fish_use_subcommand' -a '%s' -d '%s'\n", c.Name, fishEscape(c.Use))
	}
	b.WriteString("complete -c berth -n '__fish_seen_subcommand_from completion' -a 'bash zsh fish'\n")
	b.WriteString("complete -c berth -n '__fish_seen_subcommand_from panel' -a 'list current use'\n")
	b.WriteString("complete -c berth -n '__fish_seen_subcommand_from ci' -a 'setup'\n")
	b.WriteString("complete -c berth -n '__fish_seen_subcommand_from backup' -a 'decrypt'\n")
	for _, g := range groups {
		for _, c := range subcommands[g.Name] {
			_, verb, _ := strings.Cut(c.Name, " ")
			fmt.Fprintf(&b, "complete -c berth -n '__fish_seen_subcommand_from %s' -a '%s' -d '%s'\n", g.Name, verb, fishEscape(c.Use))
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

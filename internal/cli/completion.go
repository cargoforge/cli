package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// `cargoforge completion bash|zsh|fish` prints a completion script for the
// commands and their subcommands. Install:
//
//	bash: cargoforge completion bash > ~/.local/share/bash-completion/completions/cargoforge
//	zsh:  cargoforge completion zsh > "${fpath[1]}/_cargoforge"
//	fish: cargoforge completion fish > ~/.config/fish/completions/cargoforge.fish

// subcommands are the words that can follow a command.
var subcommands = map[string][]string{
	"dev":        {"up", "down", "logs", "ps", "attach", "stats", "shell", "exec", "restart", "build", "cron", "config", "env", "runtime"},
	"env":        {"ls", "set", "unset"},
	"egress":     {"status", "on", "off", "allow", "disallow"},
	"cron":       {"ls", "run", "logs"},
	"dead-man":   {"status", "check-in", "on", "off"},
	"completion": {"bash", "zsh", "fish"},
}

func (a *App) completion(_ context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: cargoforge completion bash|zsh|fish")
	}
	var names []string
	for _, c := range commands() {
		names = append(names, c.name)
	}
	subs := sortedKeys(subcommands)
	switch args[0] {
	case "bash":
		a.printf("%s", bashCompletion(names, subs))
	case "zsh":
		a.printf("%s", zshCompletion(subs))
	case "fish":
		a.printf("%s", fishCompletion(subs))
	default:
		return fmt.Errorf("no completion for %q: use bash, zsh or fish", args[0])
	}
	return nil
}

func bashCompletion(names, subs []string) string {
	var b strings.Builder
	b.WriteString("# cargoforge completion for bash: source it, or save it to\n")
	b.WriteString("# ~/.local/share/bash-completion/completions/cargoforge\n")
	b.WriteString("_cargoforge() {\n")
	b.WriteString("  local cur=${COMP_WORDS[COMP_CWORD]}\n")
	b.WriteString("  if [ \"$COMP_CWORD\" -eq 1 ]; then\n")
	fmt.Fprintf(&b, "    COMPREPLY=($(compgen -W %q -- \"$cur\"))\n", strings.Join(names, " "))
	b.WriteString("    return\n  fi\n")
	b.WriteString("  if [ \"$COMP_CWORD\" -eq 2 ]; then\n    case ${COMP_WORDS[1]} in\n")
	for _, s := range subs {
		fmt.Fprintf(&b, "      %s) COMPREPLY=($(compgen -W %q -- \"$cur\")) ;;\n", s, strings.Join(subcommands[s], " "))
	}
	b.WriteString("    esac\n  fi\n}\ncomplete -o default -F _cargoforge cargoforge\n")
	return b.String()
}

func zshCompletion(subs []string) string {
	var b strings.Builder
	b.WriteString("#compdef cargoforge\n")
	b.WriteString("# cargoforge completion for zsh: save it as _cargoforge in a folder on $fpath.\n")
	b.WriteString("_cargoforge() {\n  local -a cmds\n  cmds=(\n")
	for _, c := range commands() {
		fmt.Fprintf(&b, "    %s\n", zshQuote(c.name+":"+c.summary))
	}
	b.WriteString("  )\n  if (( CURRENT == 2 )); then\n    _describe command cmds\n    return\n  fi\n")
	b.WriteString("  if (( CURRENT == 3 )); then\n    case $words[2] in\n")
	for _, s := range subs {
		fmt.Fprintf(&b, "      %s) compadd %s ;;\n", s, strings.Join(subcommands[s], " "))
	}
	b.WriteString("      *) _files ;;\n    esac\n    return\n  fi\n  _files\n}\n")
	b.WriteString("if [ \"$funcstack[1]\" = \"_cargoforge\" ]; then\n  _cargoforge \"$@\"\nelse\n  compdef _cargoforge cargoforge\nfi\n")
	return b.String()
}

func zshQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func fishCompletion(subs []string) string {
	var b strings.Builder
	b.WriteString("# cargoforge completion for fish: save it as ~/.config/fish/completions/cargoforge.fish\n")
	b.WriteString("complete -c cargoforge -f\n")
	cmds := commands()
	for _, c := range cmds {
		fmt.Fprintf(&b, "complete -c cargoforge -n __fish_use_subcommand -a %s -d %s\n", c.name, fishQuote(c.summary))
	}
	for _, s := range subs {
		fmt.Fprintf(&b, "complete -c cargoforge -n '__fish_seen_subcommand_from %s' -a %s\n", s, fishQuote(strings.Join(subcommands[s], " ")))
	}
	return b.String()
}

func fishQuote(s string) string {
	return "'" + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), "'", `\'`) + "'"
}

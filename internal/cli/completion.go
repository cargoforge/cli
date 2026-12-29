package cli

import (
	"context"
	"errors"
	"fmt"
)

// `cargoforge completion bash|zsh|fish` prints a completion script. It
// completes commands, subcommands and flags, and values from the account
// (projects, services, versions, env var names, cron jobs...) by calling
// `cargoforge __complete` (complete.go) on each Tab. Install:
//
//	bash: cargoforge completion bash > ~/.local/share/bash-completion/completions/cargoforge
//	zsh:  cargoforge completion zsh > "${fpath[1]}/_cargoforge"
//	fish: cargoforge completion fish > ~/.config/fish/completions/cargoforge.fish

// subcommands are the words that can follow a command.
var subcommands = map[string][]string{
	"dev":           {"up", "down", "logs", "ps", "attach", "stats", "shell", "exec", "restart", "build", "cron", "config", "env", "runtime"},
	"env":           {"ls", "set", "unset", "inherit"},
	"links":         {"ls", "add", "rm"},
	"egress":        {"status", "on", "off", "allow", "disallow", "ip"},
	"spend-caps":    {"show", "set"},
	"scan-gate":     {"show", "set"},
	"image-signing": {"show", "set"},
	"rollout":       {"status", "on", "off", "promote", "rollback"},
	"alerts":        {"ls", "add", "rm"},
	"settings":      {"show", "export"},
	"modules":       {"ls", "show", "publish", "share", "unshare", "withdraw", "expand"},
	"members":       {"ls", "set", "rm"},
	"log-settings":  {"show", "set"},
	"second-region": {"show", "set", "off", "return"},
	"telemetry":     {"status", "on", "off", "metrics", "send", "test", "unsend"},
	"log-drains":    {"ls", "add", "rm", "test"},
	"preview-data":  {"show", "set", "refresh"},
	"ci":            {"trust"},
	"cron":          {"ls", "run", "logs", "download", "show", "create", "set", "pause", "resume"},
	"runs":          {"ls", "show", "download"},
	"pipeline":      {"run", "ls", "show", "logs", "download", "cancel"},
	"runner":        {"ls", "add", "rm", "start"},
	"backups":       {"ls", "create", "show", "download"},
	"dead-man":      {"status", "check-in", "on", "off"},
	"locked-page":   {"show", "set", "clear"},
	"domains":       {"ls", "add", "rm", "edge"},
	"webhooks":      {"ls", "add", "rm", "test", "deliveries"},
	"child-keys":    {"ls", "create", "rm"},
	"environment":   {"ls", "start", "show", "commit", "sandbox", "pr", "merge", "end"},
	"snapshot":      {"ls", "create", "show", "fork", "rm"},
	"support":       {"ls", "open", "show", "reply", "close"},
	"completion":    {"bash", "zsh", "fish"},
}

func (a *App) completion(_ context.Context, args []string) error {
	if asksForHelp(args) {
		return a.flags("completion bash|zsh|fish", "completion").Parse(args)
	}
	if len(args) != 1 {
		return errors.New("usage: cargoforge completion bash|zsh|fish")
	}
	switch args[0] {
	case "bash":
		a.printf("%s", bashCompletion)
	case "zsh":
		a.printf("%s", zshCompletion)
	case "fish":
		a.printf("%s", fishCompletion)
	default:
		return fmt.Errorf("no completion for %q: use bash, zsh or fish", args[0])
	}
	return nil
}

// Each script hands the words typed so far to `cargoforge __complete`, which
// prints candidates ("value<Tab>description") and then ":files" or ":none".

const bashCompletion = `# cargoforge completion for bash: source it, or save it to
# ~/.local/share/bash-completion/completions/cargoforge
# To cycle through the choices on each Tab: bind 'TAB:menu-complete'
_cargoforge() {
  local line=${COMP_LINE:0:$COMP_POINT} cur=${COMP_WORDS[COMP_CWORD]} i
  local -a words out
  read -ra words <<< "$line"
  [[ -z $line || $line == *[[:space:]] ]] && words+=("")
  local IFS=$'\n'
  out=($("$1" __complete "${words[@]:1}" 2>/dev/null))
  local n=${#out[@]} directive=":none"
  if (( n > 0 )); then directive=${out[n-1]}; unset 'out[n-1]'; fi
  # bash splits words at "=" and ":"; drop what it won't replace.
  local word=${words[${#words[@]}-1]} strip
  strip=$(( ${#word} - ${#cur} ))
  COMPREPLY=()
  for i in "${out[@]}"; do
    i=${i%%$'\t'*}
    (( strip > 0 )) && i=${i:strip}
    COMPREPLY+=("$i")
  done
  if [[ $directive != ":files" ]] && type compopt &>/dev/null; then
    compopt +o default 2>/dev/null
  fi
}
complete -o default -F _cargoforge cargoforge
`

const zshCompletion = `#compdef cargoforge
# cargoforge completion for zsh: save it as _cargoforge in a folder on $fpath.
_cargoforge() {
  local -a out cands
  local line directive
  out=("${(@f)$(${words[1]} __complete "${(@)words[2,CURRENT]}" 2>/dev/null)}")
  directive=${out[-1]}
  out=("${(@)out[1,-2]}")
  for line in "${out[@]}"; do
    [[ -z $line ]] && continue
    if [[ $line == *$'\t'* ]]; then
      cands+=("${${line%%$'\t'*}//:/\\:}:${line#*$'\t'}")
    else
      cands+=("${line//:/\\:}")
    fi
  done
  (( ${#cands} )) && _describe -t values value cands
  [[ $directive == ":files" ]] && _files
  return 0
}
if [ "$funcstack[1]" = "_cargoforge" ]; then
  _cargoforge "$@"
else
  compdef _cargoforge cargoforge
fi
`

const fishCompletion = `# cargoforge completion for fish: save it as ~/.config/fish/completions/cargoforge.fish
function __cargoforge_complete
    set -l words (commandline -opc)
    set -l cur (commandline -ct)
    set -l out ($words[1] __complete $words[2..-1] "$cur" 2>/dev/null)
    set -q out[1]; or return
    set -l directive $out[-1]
    set -e out[-1]
    printf '%s\n' $out
    if test "$directive" = ":files"
        __fish_complete_path "$cur"
    end
end
complete -c cargoforge -f -a '(__cargoforge_complete)'
`

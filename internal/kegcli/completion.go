package kegcli

import (
	"fmt"
	"io"
	"strings"
)

func runCompletion(args []string, out, errOut io.Writer) error {
	if len(args) != 1 {
		return usageErrorf("usage: keg completion bash|zsh|fish")
	}
	switch strings.ToLower(strings.TrimSpace(args[0])) {
	case "bash":
		fmt.Fprint(out, bashCompletion)
	case "zsh":
		fmt.Fprint(out, zshCompletion)
	case "fish":
		fmt.Fprint(out, fishCompletion)
	default:
		return usageErrorf("unsupported shell %q (expected bash, zsh, or fish)", args[0])
	}
	return nil
}

const kegCommands = "login logout init clone unmount mounts start status summary diff add rm mv restore unstage commit log show branch switch checkout pull push refs remote tags blame conflicts discard shelve unshelve undo oplog op gc completion help"

const bashCompletion = `# bash completion for keg
_keg_completions() {
  local cur prev words
  cur="${COMP_WORDS[COMP_CWORD]}"
  prev="${COMP_WORDS[COMP_CWORD-1]}"
  local commands="` + kegCommands + `"
  if [[ ${COMP_CWORD} -eq 1 ]]; then
    COMPREPLY=( $(compgen -W "${commands}" -- "${cur}") )
    return 0
  fi
  case "${COMP_WORDS[1]}" in
    remote) COMPREPLY=( $(compgen -W "-v origin backend" -- "${cur}") ) ;;
    branch) COMPREPLY=( $(compgen -W "create switch delete list --force" -- "${cur}") ) ;;
    shelve) COMPREPLY=( $(compgen -W "list delete" -- "${cur}") ) ;;
    completion) COMPREPLY=( $(compgen -W "bash zsh fish" -- "${cur}") ) ;;
  esac
}
complete -F _keg_completions keg
`

const zshCompletion = `#compdef keg
_keg() {
  local -a commands
  commands=(
    'login:Sign in with SSO'
    'init:Initialize a per-user mount'
    'clone:Ingest/select a repository'
    'status:Show status'
    'diff:Show changes'
    'add:Stage changes'
    'commit:Create local commit'
    'log:Show local commits'
    'branch:Manage branches'
    'switch:Switch branch'
    'pull:Refresh workspace'
    'push:Publish local commits'
    'shelve:Save changes aside'
    'unshelve:Restore shelved changes'
    'undo:Undo last operation'
    'oplog:Show operation log'
    'gc:Garbage-collect snapshot blobs'
    'completion:Print shell completion'
  )
  _describe 'command' commands
}
compdef _keg keg
`

const fishCompletion = `# fish completion for keg
complete -c keg -f -n '__fish_use_subcommand' -a '` + kegCommands + `'
complete -c keg -n '__fish_seen_subcommand_from completion' -a 'bash zsh fish'
complete -c keg -n '__fish_seen_subcommand_from shelve' -a 'list delete'
`

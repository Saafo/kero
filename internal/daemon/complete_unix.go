//go:build darwin || linux

package daemon

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"kero/internal/proto"
)

// zshCompleter owns one lazy, long-lived background zsh worker that runs
// compinit -C once and intercepts compadd inside a ZLE widget to serve
// native zsh completion candidates to any local pane without slowing down
// app startup or spawning a shell per pane.
type zshCompleter struct {
	dir string // kerod data dir for zdotdir, compdump and query file

	mu      sync.Mutex
	started bool
	ready   atomic.Bool
	closed  bool

	workDir string
	proc    *ptyProc
	lines   chan string
	seq     int64
}

func newZshCompleter(dir string) *zshCompleter {
	return &zshCompleter{dir: dir}
}

// Warm starts the shared zsh completion worker in the background if it has
// not been started yet.
func (z *zshCompleter) Warm() {
	z.mu.Lock()
	if z.closed || z.started {
		z.mu.Unlock()
		return
	}
	z.started = true
	z.mu.Unlock()
	go z.start()
}

// Ready reports whether the background worker has finished compinit.
func (z *zshCompleter) Ready() bool { return z.ready.Load() }

// Close terminates the background zsh worker if running.
func (z *zshCompleter) Close() {
	z.mu.Lock()
	if z.closed {
		z.mu.Unlock()
		return
	}
	z.closed = true
	proc := z.proc
	z.proc = nil
	z.ready.Store(false)
	z.mu.Unlock()
	if proc != nil {
		proc.Kill()
		_ = proc.Close()
	}
}

func (z *zshCompleter) start() {
	zshPath, err := exec.LookPath("zsh")
	if err != nil {
		return
	}

	workDir := filepath.Join(os.TempDir(), fmt.Sprintf("kero-comp-%d", os.Getpid()))
	if z.dir != "" {
		workDir = filepath.Join(z.dir, "complete")
	}
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return
	}
	if err := os.WriteFile(filepath.Join(workDir, ".zshrc"), []byte(zshCompleterRC), 0o600); err != nil {
		return
	}
	dump := filepath.Join(workDir, "zcompdump")
	queryFile := filepath.Join(workDir, "query")

	env := filteredEnv(os.Environ(), "ZDOTDIR", "KERO_ZDOTDIR")
	env = append(env,
		"TERM=xterm-256color",
		"ZDOTDIR="+workDir,
		"KERO_COMPDUMP="+dump,
		"KERO_QUERY="+queryFile,
	)

	proc, err := startPTY(ptyOptions{
		Path: zshPath,
		Args: []string{"zsh", "-i"},
		Dir:  proto.Home(),
		Env:  env,
		Cols: 240,
		Rows: 48,
	})
	if err != nil {
		return
	}

	lines := make(chan string, 256)
	go func() {
		sc := bufio.NewScanner(proc)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			lines <- strings.TrimRight(sc.Text(), "\r")
		}
		close(lines)
	}()

	timer := time.NewTimer(6 * time.Second)
	defer timer.Stop()
	ok := false
	for !ok {
		select {
		case line, open := <-lines:
			if !open {
				proc.Kill()
				_ = proc.Close()
				return
			}
			if strings.Contains(line, "__KERO_COMP_READY__") {
				ok = true
			}
		case <-timer.C:
			proc.Kill()
			_ = proc.Close()
			return
		}
	}

	z.mu.Lock()
	if z.closed {
		z.mu.Unlock()
		proc.Kill()
		_ = proc.Close()
		return
	}
	z.workDir = workDir
	z.proc = proc
	z.lines = lines
	z.ready.Store(true)
	z.mu.Unlock()
}

// Complete queries the shared zsh worker for completion candidates for line
// at cursor (byte offset) in dir. If the worker is still warming up, it
// starts warming and returns Ready=false immediately without blocking.
func (z *zshCompleter) Complete(ctx context.Context, p proto.CompleteParams) proto.CompleteResult {
	res := proto.CompleteResult{}
	line := p.Line
	cursor := min(max(p.Cursor, 0), len(line))
	res.ReplaceStart, res.ReplaceEnd = proto.TokenBounds(line, cursor)

	if !z.ready.Load() {
		z.Warm()
		return res
	}

	z.mu.Lock()
	defer z.mu.Unlock()
	if z.closed || z.proc == nil || !z.ready.Load() {
		return res
	}

	z.seq++
	id := strconv.FormatInt(z.seq, 10)
	dir := p.Dir
	if dir == "" {
		dir = proto.Home()
	}
	// Flatten newlines in the prefix sent to the single-line query file:
	// complete against the active segment up to cursor.
	prefix := line[:cursor]
	if nl := strings.LastIndexByte(prefix, '\n'); nl >= 0 {
		prefix = prefix[nl+1:]
	}
	// Query file format (4 lines): id, dir, cursor, line.
	payload := id + "\n" + dir + "\n" + strconv.Itoa(len(prefix)) + "\n" + prefix + "\n"
	if err := os.WriteFile(filepath.Join(z.workDir, "query"), []byte(payload), 0o600); err != nil {
		return res
	}

	// Drain any stale buffered output before triggering the widget.
	for {
		select {
		case _, open := <-z.lines:
			if !open {
				z.resetLocked()
				return res
			}
		default:
			goto trigger
		}
	}

trigger:
	if _, err := z.proc.Write([]byte{'\t'}); err != nil {
		z.resetLocked()
		return res
	}

	beginMark := "__KERO_BEGIN__" + id
	endMark := "__KERO_END__" + id
	inBlock := false
	var rawLines []string

	timeout := time.NewTimer(450 * time.Millisecond)
	defer timeout.Stop()
	for {
		select {
		case l, open := <-z.lines:
			if !open {
				z.resetLocked()
				return res
			}
			// Strip leading ANSI/space noise ZLE may emit before the marker.
			if idx := strings.Index(l, beginMark); idx >= 0 {
				inBlock = true
				continue
			}
			if strings.Contains(l, endMark) {
				res.Ready = true
				word := line[res.ReplaceStart:cursor]
				res.Items = proto.FilterCompletionItems(parseZshCandidates(rawLines), word, 40)
				return res
			}
			if inBlock {
				rawLines = append(rawLines, l)
			}
		case <-timeout.C:
			return res
		case <-ctx.Done():
			return res
		}
	}
}

func (z *zshCompleter) resetLocked() {
	z.ready.Store(false)
	if z.proc != nil {
		z.proc.Kill()
		_ = z.proc.Close()
		z.proc = nil
	}
	z.started = false
}

func filteredEnv(env []string, drop ...string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		skip := false
		for _, d := range drop {
			if k == d {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, kv)
		}
	}
	return out
}

func parseZshCandidates(lines []string) []proto.CompletionItem {
	seen := make(map[string]struct{}, len(lines))
	out := make([]proto.CompletionItem, 0, min(len(lines), 128))
	for _, l := range lines {
		parts := strings.Split(l, "\x1f")
		if len(parts) < 5 {
			continue
		}
		group := strings.TrimSpace(parts[0])
		val := parts[1]
		disp := parts[2]
		detail := strings.TrimSpace(parts[3])
		kind := strings.TrimSpace(parts[4])
		if val == "" {
			continue
		}
		if _, dup := seen[val]; dup {
			continue
		}
		seen[val] = struct{}{}
		if disp == "" {
			disp = val
		}
		if kind == "" || (kind == "file" && strings.Contains(strings.ToLower(group), "director")) {
			kind = inferCompletionKind(group, val)
		}
		if kind == "dir" {
			if !strings.HasSuffix(val, "/") {
				val += "/"
			}
			if !strings.HasSuffix(disp, "/") {
				disp += "/"
			}
		}
		out = append(out, proto.CompletionItem{
			Value:   val,
			Display: disp,
			Detail:  detail,
			Group:   normalizeGroup(group, kind),
			Kind:    kind,
		})
	}
	return out
}

func inferCompletionKind(group, val string) string {
	lg := strings.ToLower(group)
	switch {
	case strings.Contains(lg, "branch") || strings.Contains(lg, "head") || strings.Contains(lg, "ref") || strings.Contains(lg, "tag"):
		return "branch"
	case strings.HasPrefix(val, "-") || strings.Contains(lg, "option"):
		return "flag"
	case strings.HasSuffix(val, "/") || strings.Contains(lg, "director"):
		return "dir"
	case strings.Contains(lg, "file"):
		return "file"
	case strings.Contains(lg, "command") || strings.Contains(lg, "external") || strings.Contains(lg, "builtin") || strings.Contains(lg, "alias"):
		return "cmd"
	default:
		return ""
	}
}

func normalizeGroup(group, kind string) string {
	g := strings.TrimSpace(group)
	g = strings.TrimPrefix(g, "-default-")
	if g != "" {
		return g
	}
	switch kind {
	case "branch":
		return "branch"
	case "flag":
		return "option"
	case "dir", "file":
		return "file"
	case "cmd":
		return "command"
	default:
		return ""
	}
}

const zshCompleterRC = `
stty -echo 2>/dev/null
exec 3>&1
setopt auto_cd
unsetopt prompt_sp prompt_cr beep list_beep always_last_prompt
PROMPT=''
RPROMPT=''
ZLE_RPROMPT_INDENT=0
COLUMNS=999
LINES=999
LISTMAX=999999

for __d in /opt/homebrew/share/zsh/site-functions /usr/local/share/zsh/site-functions /usr/share/zsh/site-functions "$HOME/.zsh/completions" "$HOME/.zfunc"; do
  [[ -d $__d ]] && fpath=("$__d" $fpath)
done
unset __d

autoload -Uz compinit
compinit -C -d "${KERO_COMPDUMP:-/tmp/kero-zcompdump}" 2>/dev/null

zstyle ':completion:*' menu no
zstyle ':completion:*' list-colors ''
zstyle ':completion:*' group-name ''
zstyle ':completion:*' matcher-list 'm:{a-zA-Z}={A-Za-z} l:|=* r:|=*'

typeset -ga __kero_out
typeset -g __kero_capturing=0
typeset -g __kero_needle=""

compadd() {
  if (( ! __kero_capturing )); then
    builtin compadd "$@"
    return
  fi

  local -a orig=("$@")
  local -a f_O f_A f_D f_d f_J f_V f_X f_p f_P f_s f_S f_a f_k f_f
  local -a f_dummy
  zparseopts -D -E -K -- \
    O:=f_O A:=f_A D:=f_D \
    d:=f_d J:=f_J V:=f_V X:=f_X \
    p:=f_p P:=f_P s:=f_s S:=f_S \
    a=f_a k=f_k f=f_f \
    q=f_dummy Q=f_dummy l=f_dummy U=f_dummy 1=f_dummy 2=f_dummy n=f_dummy C=f_dummy E:=f_dummy \
    F:=f_dummy M:=f_dummy W:=f_dummy I:=f_dummy i:=f_dummy r:=f_dummy R:=f_dummy x:=f_dummy \
    o::=f_dummy

  if (( $#f_O || $#f_A || $#f_D )); then
    builtin compadd "${orig[@]}"
    return
  fi

  [[ "$1" == "--" ]] && shift

  local grp="${f_X[2]:-${f_J[2]:-${f_V[2]:-}}}"
  grp="${grp#%\{*%\} }"
  local pfx="${f_P[2]:-}${f_p[2]:-}"
  local sfx="${f_s[2]:-}${f_S[2]:-}"
  local kind=""
  (( $#f_f )) && kind="file"
  [[ "$sfx" == "/" ]] && kind="dir"

  local -a vals=()
  if (( $#f_a )); then
    local name
    for name in "$@"; do
      vals+=("${(@P)name}")
    done
  elif (( $#f_k )); then
    local name
    for name in "$@"; do
      vals+=("${(@kP)name}")
    done
  else
    vals=("$@")
  fi

  local -a disps=()
  if (( $#f_d )); then
    local dname="${f_d[2]}"
    disps=("${(@P)dname}")
  fi

  local i v d desc full
  for (( i = 1; i <= $#vals && $#__kero_out < 400; i++ )); do
    v="${vals[i]}"
    [[ -z "$v" ]] && continue
    full="${pfx}${v}"
    if [[ "$sfx" == "/" && "$full" != */ ]]; then
      full="${full}/"
    fi
    d=""
    desc=""
    if (( i <= $#disps )); then
      d="${disps[i]}"
      if [[ "$d" == *" -- "* ]]; then
        desc="${d#* -- }"
        d="${d%% -- *}"
      elif [[ "$d" == *"  "* ]]; then
        desc="${${d#*  }## #}"
        d="${d%%  *}"
      fi
    fi
    [[ -z "$d" ]] && d="$full"
    if [[ -n "$__kero_needle" ]]; then
      [[ "${(L)full}" == *"$__kero_needle"* || "${(L)d}" == *"$__kero_needle"* ]] || continue
    fi
    grp="${grp//$'\n'/ }"
    full="${full//$'\n'/ }"
    d="${d//$'\n'/ }"
    desc="${desc//$'\n'/ }"
    __kero_out+=("${grp}"$'\x1f'"${full}"$'\x1f'"${d}"$'\x1f'"${desc}"$'\x1f'"${kind}")
  done

  builtin compadd "${orig[@]}"
}

__kero_do_complete() {
  local __id __dir __cur __line
  if [[ -r "$KERO_QUERY" ]]; then
    {
      IFS= read -r __id
      IFS= read -r __dir
      IFS= read -r __cur
      IFS= read -r __line
    } < "$KERO_QUERY"
  fi
  [[ -n "$__dir" ]] && builtin cd -q -- "$__dir" 2>/dev/null
  local __pre="${__line[1,${__cur:-${#__line}}]}"
  local __tok="${__pre##*[[:space:]\;\|\&]}"
  __tok="${__tok##*/}"
  __tok="${__tok//\\ / }"
  __kero_needle="${(L)__tok}"
  __kero_out=()
  __kero_capturing=1
  BUFFER="$__line"
  CURSOR="${__cur:-${#__line}}"
  zle complete-word 2>/dev/null
  __kero_capturing=0
  __kero_needle=""
  print -r -u3 -- ""
  print -r -u3 -- "__KERO""_BEGIN__${__id}"
  local item
  for item in "${__kero_out[@]}"; do
    print -r -u3 -- "$item"
  done
  print -r -u3 -- "__KERO""_END__${__id}"
  BUFFER=""
  CURSOR=0
}
zle -N __kero_do_complete
bindkey '^I' __kero_do_complete
print -r -u3 -- "__KERO""_COMP_READY__"
`

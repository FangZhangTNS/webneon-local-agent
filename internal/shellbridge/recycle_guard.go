package shellbridge

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// RecycleGuardHit describes a blocked permanent deletion operation detected by
// the opencode recycle-only command scanner.
type RecycleGuardHit struct {
	Verb   string
	Kind   string // "command" | "api" | "recycle-empty" | "encoded"
	Sample string
}

type guardToken struct {
	text   string
	quoted bool
}

type guardSegment struct {
	text  string
	start int
	end   int
}

const maxGuardDepth = 4

var (
	// Words after which a command may follow. Each is skipped by skipGuardPrefix().
	guardPrefixWords = map[string]bool{
		"sudo": true, "do": true, "then": true, "else": true, "elif": true,
		"if": true, "while": true, "until": true, "!": true, "time": true,
		"command": true, "builtin": true, "exec": true, "nohup": true,
		"env": true, "xargs": true, "nice": true, "ionice": true,
		"stdbuf": true, "timeout": true, "call": true,
	}

	// Hosts whose inline argument is code that runs: shells (-c / -Command) and
	// language runtimes (-c / -e / -p). A script path argument is not followed.
	guardInlineHosts = map[string]bool{
		"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "fish": true,
		"pwsh": true, "powershell": true, "cmd": true,
		"python": true, "python3": true, "py": true,
		"node": true, "nodejs": true,
		"ruby": true, "perl": true, "php": true,
	}

	// Case-sensitive flags that consume the following token as their value.
	// Note: for xargs, `-P` (max-procs) takes a value while `-p` (interactive) does NOT.
	guardValuedFlags = map[string]map[string]bool{
		"sudo":    {"-u": true, "-g": true, "-p": true, "-c": true, "-C": true, "-h": true, "-r": true, "-t": true, "-d": true, "-D": true, "-R": true, "-T": true, "-U": true},
		"env":     {"-u": true, "-C": true, "-c": true},
		"xargs":   {"-I": true, "-i": true, "-n": true, "-P": true, "-L": true, "-l": true, "-s": true, "-d": true, "-E": true, "-e": true, "-a": true},
		"nice":    {"-n": true},
		"ionice":  {"-c": true, "-n": true, "-p": true},
		"stdbuf":  {"-i": true, "-o": true, "-e": true},
		"timeout": {"-s": true, "-k": true},
	}

	guardCommandVerbs = map[string]bool{
		// POSIX
		"rm": true, "rmdir": true, "unlink": true, "shred": true, "srm": true, "sdelete": true,
		// cmd.exe
		"del": true, "erase": true, "rd": true,
		// PowerShell: Remove-Item and its built-in alias
		"remove-item": true, "ri": true,
	}

	// Wiping the Recycle Bin destroys the safety net this guardrail exists for.
	guardRecycleEmptyVerbs = map[string]bool{
		"clear-recyclebin": true,
	}

	// Language/API calls that delete without a shell verb. Matched against a
	// single command token, never against prose.
	guardAPIPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)^\[?[\w.]+\]?::delete(?:file|directory)?$`),
		regexp.MustCompile(`(?i)^(?:file|directory)\.delete$`),
		regexp.MustCompile(`(?i)^(?:deletefile|deletedirectory)$`),
		regexp.MustCompile(`(?i)^(?:os|shutil|pathlib|path|p|fs(?:\.promises)?|fsp|fspromises)\.(?:remove|unlink|rmdir|rmtree|rm|rmsync|unlinksync|rmdirsync|tree)$`),
		regexp.MustCompile(`(?i)^[\w$.]*\.(?:unlink|rmtree|rmsync|unlinksync)$`),
		regexp.MustCompile(`(?i)^(?:unlinksync|rmsync|rmdirsync)$`),
	}

	// find(1) verbs that delete without a command in command position.
	guardFindExec = map[string]bool{
		"-exec": true, "-execdir": true, "-ok": true, "-okdir": true,
	}

	guardPwshValuedPrefixes = []string{
		"-executionpolicy", "-windowstyle", "-workingdirectory",
		"-inputformat", "-outputformat", "-configurationname",
		"-settingsfile", "-custompipename", "-version",
	}
	guardPwshValuedAliases = map[string]bool{
		"-ep": true, "-wd": true, "-if": true, "-of": true, "-ws": true,
	}
	guardPosixShells = map[string]bool{
		"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "fish": true,
	}
	guardPosixValued = map[string]bool{
		"-o": true, "+o": true, "--rcfile": true, "--init-file": true,
	}
	guardPyValued = map[string]bool{
		"-W": true, "-X": true, "-Q": true, "--check-hash-based-pycs": true,
	}
	guardNodeValued = map[string]bool{
		"-r": true, "--require": true, "--import": true, "--loader": true,
		"--experimental-loader": true, "--conditions": true, "-C": true,
		"--env-file": true, "--max-old-space-size": true, "--title": true,
		"--redirect-warnings": true,
	}
	guardOtherHostValued = map[string]bool{
		"-I": true, "-r": true, "-M": true, "-m": true, "-c": true,
	}

	guardCmdSwitchRe     = regexp.MustCompile(`(?i)^(del|erase|rd|rmdir)(?:\.(?:exe|cmd|bat))?/`)
	guardWinPathPrefixRe = regexp.MustCompile(`^(?:[A-Za-z]:\\|\\\\|\.\\|\.\.\\)`)
	guardEnvAssignRe     = regexp.MustCompile(`^[A-Za-z_][\w]*=`)
	guardShortCFlagRe    = regexp.MustCompile(`^-[A-Za-z]*c[A-Za-z]*$`)
	guardShortPyCFlagRe  = regexp.MustCompile(`^-[A-Za-z]*c$`)
	guardDeleteFileDirRe = regexp.MustCompile(`(?i)^delete(?:file|directory)$`)
	guardDeletePermRe    = regexp.MustCompile(`(?i)DeletePermanently`)
	guardSendToRecycleRe = regexp.MustCompile(`(?i)^(?:\[?[\w.]+\]?::)?SendToRecycleBin$`)
	guardWhitespaceRe    = regexp.MustCompile(`\s+`)
)

// FindBlockedDelete returns the first permanent-delete hit, or nil when the
// command is safe. A .NET DeleteFile/DeleteDirectory call whose 3rd argument is
// SendToRecycleBin (and not DeletePermanently) is skipped as the sanctioned
// recycle-bin path, while all remaining segments and embedded command
// substitutions are still scanned.
func FindBlockedDelete(command string) *RecycleGuardHit {
	if strings.TrimSpace(command) == "" {
		return nil
	}
	return scanGuardCommand(command, 0)
}

// FormatBlockedDeleteError returns a concise, safe policy denial message.
func FormatBlockedDeleteError(hit *RecycleGuardHit) string {
	if hit == nil {
		return ""
	}
	return fmt.Sprintf("SAFE_DELETE_GUARD: permanent deletion (%s) is blocked; use `trash <path>` to move items to the Recycle Bin instead.", hit.Verb)
}

func isGuardSpace(c byte) bool {
	return c == ' ' || c == '\t'
}

func isGuardSegBreak(c byte) bool {
	switch c {
	case '\n', '\r', ';', '|', '&', '(', ')', '{', '}':
		return true
	default:
		return false
	}
}

func trimEdgeQuotes(s string) string {
	if len(s) > 0 && (s[0] == '"' || s[0] == '\'') {
		s = s[1:]
	}
	if len(s) > 0 && (s[len(s)-1] == '"' || s[len(s)-1] == '\'') {
		s = s[:len(s)-1]
	}
	return s
}

func guardBaseName(raw string) string {
	bare := trimEdgeQuotes(raw)
	// cmd.exe allows switches glued to the verb with no space: `del/f/q`, `rd/s/q`.
	if m := guardCmdSwitchRe.FindStringSubmatch(bare); len(m) == 2 {
		return strings.ToLower(m[1])
	}
	last := bare
	if idx := strings.LastIndexAny(bare, `\/`); idx >= 0 {
		last = bare[idx+1:]
	}
	low := strings.ToLower(last)
	for _, ext := range []string{".exe", ".cmd", ".bat"} {
		if strings.HasSuffix(low, ext) {
			low = low[:len(low)-len(ext)]
			break
		}
	}
	return low
}

func splitGuardSegmentsMode(command string, backslashEscapesQuote bool) ([]guardSegment, bool) {
	var out []guardSegment
	start := 0
	i := 0
	unclosedDouble := false
	for i < len(command) {
		c := command[i]
		if c == '\'' {
			i++
			for i < len(command) && command[i] != '\'' {
				i++
			}
			if i < len(command) {
				i++
			}
			continue
		}
		if c == '"' {
			quoteStart := i + 1
			i++
			closed := false
			for i < len(command) {
				ch := command[i]
				if ch == '"' {
					closed = true
					i++
					break
				}
				if ch == '\\' && backslashEscapesQuote && i+1 < len(command) {
					if command[i+1] == '"' {
						// In Windows/PowerShell, `"C:\dir\" ; cmd` ends a path with `\"`.
						// If the quoted content starts like a Windows path and `"` is followed
						// by whitespace, a segment separator, or EOF, treat `"` as closing.
						contentSoFar := command[quoteStart : i+1]
						followedByDelim := i+2 >= len(command) || isGuardSpace(command[i+2]) || isGuardSegBreak(command[i+2])
						if guardWinPathPrefixRe.MatchString(contentSoFar) && followedByDelim {
							i++ // step onto `"` and close on next iteration
							continue
						}
					}
					i += 2
					continue
				}
				i++
			}
			if !closed {
				unclosedDouble = true
			}
			continue
		}
		if isGuardSegBreak(c) {
			seg := command[start:i]
			if strings.TrimSpace(seg) != "" {
				out = append(out, guardSegment{text: seg, start: start, end: i})
			}
			i++
			start = i
			continue
		}
		i++
	}
	tail := command[start:]
	if strings.TrimSpace(tail) != "" {
		out = append(out, guardSegment{text: tail, start: start, end: len(command)})
	}
	return out, unclosedDouble
}

func splitGuardSegments(command string) []guardSegment {
	segs, unclosedDouble := splitGuardSegmentsMode(command, true)
	if !unclosedDouble {
		return segs
	}
	// Unclosed double quote in POSIX mode often means Windows trailing `\"`
	// swallowed a closing quote; re-parse without backslash-escaping `"`.
	fallback, _ := splitGuardSegmentsMode(command, false)
	return fallback
}

// extractGuardCommandSubs extracts shell command substitutions (`$(...)` and `...`)
// that occur outside single quotes (including inside double quotes).
func extractGuardCommandSubs(command string) []string {
	var subs []string
	i := 0
	inDouble := false
	for i < len(command) {
		c := command[i]
		if !inDouble && c == '\'' {
			i++
			for i < len(command) && command[i] != '\'' {
				i++
			}
			if i < len(command) {
				i++
			}
			continue
		}
		if c == '"' {
			inDouble = !inDouble
			i++
			continue
		}
		if inDouble && c == '\\' && i+1 < len(command) {
			next := command[i+1]
			if next == '"' || next == '\\' || next == '$' || next == '`' {
				i += 2
				continue
			}
		}
		if c == '$' && i+1 < len(command) && command[i+1] == '(' {
			depth := 1
			bodyStart := i + 2
			j := bodyStart
			subInSingle := false
			subInDouble := false
			for j < len(command) && depth > 0 {
				ch := command[j]
				if !subInDouble && ch == '\'' {
					subInSingle = !subInSingle
				} else if !subInSingle && ch == '"' {
					subInDouble = !subInDouble
				} else if subInDouble && ch == '\\' && j+1 < len(command) {
					j += 2
					continue
				} else if !subInSingle && !subInDouble {
					if ch == '(' {
						depth++
					} else if ch == ')' {
						depth--
					}
				}
				j++
			}
			if depth == 0 {
				body := strings.TrimSpace(command[bodyStart : j-1])
				if body != "" {
					subs = append(subs, body)
				}
				i = j
				continue
			}
		}
		if c == '`' {
			j := i + 1
			found := -1
			for j < len(command) {
				if command[j] == '\\' && j+1 < len(command) {
					j += 2
					continue
				}
				if command[j] == '`' {
					found = j
					break
				}
				j++
			}
			if found > i+1 {
				body := strings.TrimSpace(command[i+1 : found])
				if body != "" {
					subs = append(subs, body)
				}
				i = found + 1
				continue
			}
		}
		i++
	}
	return subs
}

func tokenizeGuardSegment(segment string) []guardToken {
	var tokens []guardToken
	i := 0
	for i < len(segment) {
		for i < len(segment) && isGuardSpace(segment[i]) {
			i++
		}
		if i >= len(segment) {
			break
		}
		var sb strings.Builder
		quoted := false
		for i < len(segment) && !isGuardSpace(segment[i]) {
			c := segment[i]
			if c == '\'' {
				quoted = true
				i++
				for i < len(segment) && segment[i] != '\'' {
					sb.WriteByte(segment[i])
					i++
				}
				if i < len(segment) {
					i++
				}
				continue
			}
			if c == '"' {
				quoted = true
				quoteStart := i + 1
				i++
				for i < len(segment) && segment[i] != '"' {
					if segment[i] == '\\' && i+1 < len(segment) {
						next := segment[i+1]
						if next == '"' {
							contentSoFar := segment[quoteStart : i+1]
							if guardWinPathPrefixRe.MatchString(contentSoFar) &&
								(i+2 >= len(segment) || isGuardSpace(segment[i+2])) {
								sb.WriteByte('\\')
								i++
								break
							}
							sb.WriteByte('"')
							i += 2
							continue
						}
						if next == '\\' {
							sb.WriteByte('\\')
							i += 2
							continue
						}
					}
					sb.WriteByte(segment[i])
					i++
				}
				if i < len(segment) && segment[i] == '"' {
					i++
				}
				continue
			}
			sb.WriteByte(c)
			i++
		}
		if sb.Len() > 0 {
			tokens = append(tokens, guardToken{text: sb.String(), quoted: quoted})
		}
	}
	return tokens
}

func skipGuardPrefix(tokens []guardToken, index int) (int, string) {
	name := guardBaseName(tokens[index].text)
	valued := guardValuedFlags[name]
	j := index + 1
	if name == "timeout" {
		// `timeout 5 cmd`: the duration is a bare token.
		for j < len(tokens) {
			t := tokens[j].text
			if strings.HasPrefix(t, "-") {
				if valued[t] {
					j += 2
				} else {
					j++
				}
				continue
			}
			return j + 1, ""
		}
		return j, ""
	}
	for j < len(tokens) {
		t := tokens[j].text
		if name == "env" {
			if t == "-S" || t == "--split-string" {
				extra := ""
				if j+1 < len(tokens) {
					extra = tokens[j+1].text
				}
				return j + 2, extra
			}
			if strings.HasPrefix(t, "--split-string=") {
				return j + 1, t[len("--split-string="):]
			}
			if t == "--" {
				return j + 1, ""
			}
			if guardEnvAssignRe.MatchString(t) {
				j++
				continue
			}
		}
		if strings.HasPrefix(t, "-") && t != "-" {
			if t == "--" {
				return j + 1, ""
			}
			if valued[t] {
				j += 2
			} else {
				j++
			}
			continue
		}
		if name == "cmd" && strings.HasPrefix(t, "/") && len(t) > 1 && !strings.Contains(t, `\`) {
			j++
			continue
		}
		break
	}
	return j, ""
}

func isPwshPrefix(flagLower, full string, minLen int) bool {
	return len(flagLower) >= minLen && strings.HasPrefix(full, flagLower)
}

func isPwshValuedFlag(flagLower string) bool {
	if guardPwshValuedAliases[flagLower] || flagLower == "-w" || flagLower == "-v" {
		return true
	}
	for _, full := range guardPwshValuedPrefixes {
		if isPwshPrefix(flagLower, full, 3) {
			return true
		}
	}
	return false
}

func isPwshEncodedFlag(flagLower string) bool {
	return flagLower == "-ec" || isPwshPrefix(flagLower, "-encodedcommand", 2)
}

func isPwshCommandFlag(flagLower string) bool {
	return isPwshPrefix(flagLower, "-command", 2)
}

func isPwshFileFlag(flagLower string) bool {
	return isPwshPrefix(flagLower, "-file", 2)
}

func joinGuardTokens(tokens []guardToken, from int) string {
	if from >= len(tokens) {
		return ""
	}
	parts := make([]string, 0, len(tokens)-from)
	for _, tok := range tokens[from:] {
		parts = append(parts, tok.text)
	}
	return strings.Join(parts, " ")
}

// extractGuardInlineCode returns inline code for shells (`bash -lc "..."`,
// `pwsh -NoProfile -ExecutionPolicy Bypass -Command "..."`, `cmd /c ...`) and
// language runtimes (`python -W ignore -c "..."`, `node -r fs -e "..."`).
func extractGuardInlineCode(tokens []guardToken, index int, hostName string) (code string, encoded bool) {
	if hostName == "pwsh" || hostName == "powershell" {
		for j := index + 1; j < len(tokens); j++ {
			t := tokens[j].text
			if !strings.HasPrefix(t, "-") && !strings.HasPrefix(t, "/") {
				return "", false
			}
			norm := t
			if strings.HasPrefix(norm, "/") {
				norm = "-" + norm[1:]
			}
			norm = strings.ToLower(norm)
			colonIdx := strings.IndexByte(norm, ':')
			flag := norm
			hasColon := colonIdx > 0
			inlineVal := ""
			if hasColon {
				flag = norm[:colonIdx]
				inlineVal = t[colonIdx+1:]
			}

			if isPwshEncodedFlag(flag) {
				return "", true
			}
			if isPwshFileFlag(flag) {
				return "", false
			}
			if isPwshCommandFlag(flag) {
				if hasColon && inlineVal != "" {
					if tail := joinGuardTokens(tokens, j+1); tail != "" {
						return inlineVal + " " + tail, false
					}
					return inlineVal, false
				}
				return joinGuardTokens(tokens, j+1), false
			}
			if !hasColon && isPwshValuedFlag(flag) {
				j++
			}
		}
		return "", false
	}

	if hostName == "cmd" {
		for j := index + 1; j < len(tokens); j++ {
			t := tokens[j].text
			lower := strings.ToLower(t)
			if lower == "/c" || lower == "/k" {
				return joinGuardTokens(tokens, j+1), false
			}
			if (strings.HasPrefix(lower, "/c") || strings.HasPrefix(lower, "/k")) && len(t) > 2 && !strings.Contains(t, `\`) {
				glued := t[2:]
				if tail := joinGuardTokens(tokens, j+1); tail != "" {
					glued += " " + tail
				}
				return strings.TrimSpace(glued), false
			}
			if !strings.HasPrefix(t, "/") && !strings.HasPrefix(t, "-") {
				return "", false
			}
		}
		return "", false
	}

	if guardPosixShells[hostName] {
		for j := index + 1; j < len(tokens); j++ {
			t := tokens[j].text
			if t == "--" {
				return "", false
			}
			if t == "-c" || t == "--command" || guardShortCFlagRe.MatchString(t) {
				return joinGuardTokens(tokens, j+1), false
			}
			if strings.HasPrefix(t, "--command=") {
				return t[len("--command="):], false
			}
			if guardPosixValued[t] {
				j++
				continue
			}
			if !strings.HasPrefix(t, "-") && !strings.HasPrefix(t, "+") {
				return "", false
			}
		}
		return "", false
	}

	if hostName == "python" || hostName == "python3" || hostName == "py" {
		for j := index + 1; j < len(tokens); j++ {
			t := tokens[j].text
			if t == "-m" {
				return "", false
			}
			if t == "-c" || guardShortPyCFlagRe.MatchString(t) {
				return joinGuardTokens(tokens, j+1), false
			}
			if guardPyValued[t] {
				j++
				continue
			}
			if !strings.HasPrefix(t, "-") {
				return "", false
			}
		}
		return "", false
	}

	if hostName == "node" || hostName == "nodejs" {
		for j := index + 1; j < len(tokens); j++ {
			t := tokens[j].text
			if t == "--" {
				return "", false
			}
			if t == "-e" || t == "--eval" || t == "-p" || t == "--print" {
				return joinGuardTokens(tokens, j+1), false
			}
			if strings.HasPrefix(t, "--eval=") || strings.HasPrefix(t, "--print=") {
				return t[strings.IndexByte(t, '=')+1:], false
			}
			if guardNodeValued[t] {
				j++
				continue
			}
			if !strings.HasPrefix(t, "-") {
				return "", false
			}
		}
		return "", false
	}

	// ruby / perl / php
	for j := index + 1; j < len(tokens); j++ {
		t := tokens[j].text
		if t == "-e" || t == "-E" || t == "--eval" || (hostName == "php" && t == "-r") {
			return joinGuardTokens(tokens, j+1), false
		}
		if guardOtherHostValued[t] {
			j++
			continue
		}
		if !strings.HasPrefix(t, "-") {
			return "", false
		}
	}
	return "", false
}

func matchGuardVerb(token guardToken) *RecycleGuardHit {
	bare := trimEdgeQuotes(token.text)
	name := guardBaseName(bare)
	verb := name
	if idx := strings.LastIndex(name, "::"); idx >= 0 {
		verb = name[idx+2:]
	}
	if guardRecycleEmptyVerbs[verb] {
		return &RecycleGuardHit{Verb: verb, Kind: "recycle-empty", Sample: bare}
	}
	if guardCommandVerbs[verb] {
		return &RecycleGuardHit{Verb: verb, Kind: "command", Sample: bare}
	}
	for _, re := range guardAPIPatterns {
		if re.MatchString(bare) {
			return &RecycleGuardHit{Verb: verb, Kind: "api", Sample: bare}
		}
	}
	// Catch character-level shell escaping like `r\m` or PowerShell `Remove-`Item`.
	if !strings.Contains(bare, ":") && !strings.Contains(bare, "/") {
		unescaped := strings.ToLower(strings.NewReplacer(`\`, "", "`", "").Replace(bare))
		if guardRecycleEmptyVerbs[unescaped] {
			return &RecycleGuardHit{Verb: unescaped, Kind: "recycle-empty", Sample: bare}
		}
		if guardCommandVerbs[unescaped] {
			return &RecycleGuardHit{Verb: unescaped, Kind: "command", Sample: bare}
		}
	}
	return nil
}

func analyzeGuardFind(tokens []guardToken, index int, segment string, depth int) *RecycleGuardHit {
	restTokens := tokens[index+1:]
	for _, tok := range restTokens {
		if strings.ToLower(tok.text) == "-delete" {
			return &RecycleGuardHit{Verb: "find -delete", Kind: "command", Sample: strings.TrimSpace(segment)}
		}
	}
	execAt := -1
	for idx, tok := range restTokens {
		if guardFindExec[strings.ToLower(tok.text)] {
			execAt = idx
			break
		}
	}
	if execAt < 0 || depth >= maxGuardDepth {
		return nil
	}
	rest := joinGuardTokens(restTokens, execAt+1)
	if rest == "" {
		return nil
	}
	return scanGuardCommand(rest, depth+1)
}

func analyzeGuardSegment(segment string, depth int) *RecycleGuardHit {
	tokens := tokenizeGuardSegment(segment)
	if len(tokens) == 0 {
		return nil
	}

	i := 0
	for i < len(tokens) {
		token := tokens[i]
		name := guardBaseName(token.text)

		// POSIX variable prefix: FOO=bar rm x
		// Inside inline script code (depth > 0), also inspect the RHS for tight
		// assignments like `x=os.remove('a')` or `const r=fs.rmSync('a')`.
		if guardEnvAssignRe.MatchString(token.text) {
			if depth > 0 {
				rhs := token.text[strings.IndexByte(token.text, '=')+1:]
				if rhs != "" {
					if rhsHit := matchGuardVerb(guardToken{text: rhs}); rhsHit != nil && rhsHit.Kind == "api" {
						return rhsHit
					}
				}
			}
			i++
			continue
		}

		// Inside inline script code (`python -c`, `node -e`), skip JS/Py statement prefixes
		// such as `await`, `return`, `const/let/var x =`, or `x =`.
		if depth > 0 {
			if name == "await" || name == "return" || name == "const" || name == "let" || name == "var" {
				i++
				continue
			}
			if i+1 < len(tokens) && tokens[i+1].text == "=" {
				i += 2
				continue
			}
		}

		// PowerShell dynamic evaluation: `iex "..."` / `Invoke-Expression "..."`
		if name == "iex" || name == "invoke-expression" {
			if depth >= maxGuardDepth {
				return nil
			}
			rest := joinGuardTokens(tokens, i+1)
			if rest == "" {
				return nil
			}
			return scanGuardCommand(rest, depth+1)
		}

		// find(1) (including after prefixes like `sudo find . -delete` / `timeout 10 find ...`)
		if name == "find" {
			return analyzeGuardFind(tokens, i, segment, depth)
		}

		if guardFindExec[strings.ToLower(token.text)] {
			if depth >= maxGuardDepth {
				return nil
			}
			rest := joinGuardTokens(tokens, i+1)
			if rest == "" {
				return nil
			}
			return scanGuardCommand(rest, depth+1)
		}

		if guardInlineHosts[name] {
			if depth >= maxGuardDepth {
				return nil
			}
			code, encoded := extractGuardInlineCode(tokens, i, name)
			if encoded {
				return &RecycleGuardHit{Verb: "-encodedcommand", Kind: "encoded", Sample: token.text}
			}
			if code != "" {
				if hit := scanGuardCommand(code, depth+1); hit != nil {
					return hit
				}
			}
			return nil
		}

		if guardPrefixWords[name] {
			next, extraCode := skipGuardPrefix(tokens, i)
			if extraCode != "" && depth < maxGuardDepth {
				if hit := scanGuardCommand(extraCode, depth+1); hit != nil {
					return hit
				}
			}
			i = next
			continue
		}

		return matchGuardVerb(token)
	}
	return nil
}

func extractGuardCallArgs(command string, openParenIdx int) string {
	if openParenIdx < 0 || openParenIdx >= len(command) || command[openParenIdx] != '(' {
		return ""
	}
	depth := 0
	i := openParenIdx
	for i < len(command) {
		c := command[i]
		if c == '\'' {
			i++
			for i < len(command) && command[i] != '\'' {
				i++
			}
			if i < len(command) {
				i++
			}
			continue
		}
		if c == '"' {
			i++
			for i < len(command) && command[i] != '"' {
				if command[i] == '\\' && i+1 < len(command) {
					i += 2
				} else {
					i++
				}
			}
			if i < len(command) {
				i++
			}
			continue
		}
		if c == '(' {
			depth++
		} else if c == ')' {
			depth--
			if depth == 0 {
				return command[openParenIdx : i+1]
			}
		}
		i++
	}
	return ""
}

func splitGuardTopLevelArgs(argsParens string) []string {
	if !strings.HasPrefix(argsParens, "(") || !strings.HasSuffix(argsParens, ")") {
		return nil
	}
	inner := argsParens[1 : len(argsParens)-1]
	var out []string
	start := 0
	depth := 0
	i := 0
	for i < len(inner) {
		c := inner[i]
		if c == '\'' {
			i++
			for i < len(inner) && inner[i] != '\'' {
				i++
			}
			if i < len(inner) {
				i++
			}
			continue
		}
		if c == '"' {
			i++
			for i < len(inner) && inner[i] != '"' {
				if inner[i] == '\\' && i+1 < len(inner) {
					i += 2
				} else {
					i++
				}
			}
			if i < len(inner) {
				i++
			}
			continue
		}
		switch c {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case ',':
			if depth == 0 {
				if part := strings.TrimSpace(inner[start:i]); part != "" {
					out = append(out, part)
				}
				start = i + 1
			}
		}
		i++
	}
	if part := strings.TrimSpace(inner[start:]); part != "" {
		out = append(out, part)
	}
	return out
}

func isGuardRecycleOptionArg(arg string) bool {
	unquoted := strings.TrimSpace(trimEdgeQuotes(strings.TrimSpace(arg)))
	return guardSendToRecycleRe.MatchString(unquoted)
}

func isSanctionedGuardRecycleCall(command string, seg guardSegment, hit *RecycleGuardHit) bool {
	if hit.Kind != "api" || !guardDeleteFileDirRe.MatchString(hit.Verb) {
		return false
	}
	pos := seg.end
	for pos < len(command) && isGuardSpace(command[pos]) {
		pos++
	}
	argsParens := extractGuardCallArgs(command, pos)
	if argsParens == "" {
		return false
	}
	if guardDeletePermRe.MatchString(argsParens) {
		return false
	}
	args := splitGuardTopLevelArgs(argsParens)
	// Microsoft.VisualBasic.FileIO.FileSystem.DeleteFile(path, showUI, recycle[, onCancel])
	// Microsoft.VisualBasic.FileIO.FileSystem.DeleteDirectory(path, showUI, recycle[, onCancel])
	// In both overloads that support Recycle Bin, `recycle` is strictly the 3rd argument (index 2).
	if len(args) < 3 {
		return false
	}
	return isGuardRecycleOptionArg(args[2])
}

func truncateGuardSample(text string) string {
	flat := strings.TrimSpace(guardWhitespaceRe.ReplaceAllString(text, " "))
	if utf8.RuneCountInString(flat) <= 160 {
		return flat
	}
	count := 0
	for idx := range flat {
		if count == 157 {
			return flat[:idx] + "..."
		}
		count++
	}
	return flat
}

func scanGuardCommand(command string, depth int) *RecycleGuardHit {
	for _, seg := range splitGuardSegments(command) {
		hit := analyzeGuardSegment(seg.text, depth)
		if hit != nil {
			if isSanctionedGuardRecycleCall(command, seg, hit) {
				continue
			}
			sample := strings.TrimSpace(seg.text)
			if sample == "" {
				sample = hit.Sample
			}
			return &RecycleGuardHit{
				Verb:   hit.Verb,
				Kind:   hit.Kind,
				Sample: truncateGuardSample(sample),
			}
		}
	}
	if depth < maxGuardDepth {
		for _, sub := range extractGuardCommandSubs(command) {
			if hit := scanGuardCommand(sub, depth+1); hit != nil {
				return hit
			}
		}
	}
	return nil
}

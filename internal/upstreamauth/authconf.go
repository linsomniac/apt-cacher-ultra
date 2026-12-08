package upstreamauth

// AIDEV-NOTE: Parser for apt's auth.conf (netrc-like) format, used for
// `credentials_file`. Grammar taken from apt 2.8.3 (tag 2.8.3 of
// https://salsa.debian.org/apt-team/apt): apt-pkg/contrib/netrc.cc (function
// MaybeAddAuth), FileFd::ReadLine in apt-pkg/contrib/fileutl.cc and
// doc/apt_auth.conf.5.xml. What apt really does:
//   - Tokens are separated by space or tab only; a line ending is "\n" with a
//     trailing "\r" removed. A token the keyword state wants (machine, login,
//     password) may be on a different line than its value.
//   - `machine X` starts an entry; `login V` / `password V` take the next
//     token verbatim, whatever it is (even "machine" or "#x"); any other token
//     inside an entry, or before the first `machine`, is silently ignored.
//   - There is NO comment syntax. The Ubuntu Pro client's trailing
//     "# ubuntu-pro-client" only works because "#" and the word after it are
//     unknown tokens that apt ignores.
//   - Later duplicate login/password in one entry overwrite earlier ones; a
//     password without a login is accepted (empty user).
//
// Deliberate differences (stricter than apt, so a misread file fails loudly
// instead of sending the wrong credential or none; the documentation tells
// operators about each):
//  1. Comments: a token that starts with "#", where a keyword is expected,
//     starts a comment running to the end of the line. Apt would instead
//     ignore only that token and keep reading the rest of the line, so a
//     comment that happens to contain the word "machine", "login" or
//     "password" is a comment here and (mis)parsed by apt. A "#" inside a
//     token, or at the start of a login/password value, is part of the value
//     exactly as in apt.
//  2. An unknown token (including netrc's `default`, `account`, `macdef`) is
//     an error; apt ignores it.
//  3. An entry with no password is an error (apt would use an empty one);
//     a login or password given twice in one entry is an error (apt keeps
//     the last); `login`/`password` with no value before end of file is an
//     error.
//  4. A machine token must have a host. IPv6 literals ("[::1]"), "user@host",
//     an empty protocol, a protocol with a character outside [A-Za-z0-9+.-]
//     (a URL scheme's alphabet; otherwise "x.org/a://b" would read as
//     protocol "x.org/a"), a host with a non-ASCII byte and a non-numeric or
//     empty port are errors.
//  5. The host is lower-cased (the cache matches hosts case-insensitively).
//     apt compares it case-sensitively, so "machine ESM.example" is skipped
//     by apt but usable here; an upper-case stanza earlier in the file wins
//     here where apt would pick a later lower-case one.
//     Nothing else is case-folded, including the protocol, which apt matches
//     case-sensitively against a lower-case scheme.
//
// Errors name the line and the problem, never a token's value: a token may be
// a credential.

import (
	"fmt"
	"strings"
)

// Entry is one `machine` stanza of an auth.conf file.
type Entry struct {
	Protocol string // "" when the machine token names none, else e.g. "https"
	Host     string // lower-case
	Port     string // "" when none
	Path     string // "" or a path starting with "/"; matched as a prefix, as apt does
	Login    string
	Password string
}

// splitLines splits data into lines as apt does ("\n" ends a line, a trailing
// "\r" is dropped) and each line into tokens separated by space or tab.
func splitLines(data []byte) [][]string {
	lines := strings.Split(string(data), "\n")
	out := make([][]string, len(lines))
	for i, l := range lines {
		l = strings.TrimRight(l, "\r")
		out[i] = strings.FieldsFunc(l, func(r rune) bool { return r == ' ' || r == '\t' })
	}
	return out
}

type authState int

const (
	wantKeyword authState = iota
	wantMachine
	wantLogin
	wantPassword
)

// ParseAuthConf parses the contents of an apt auth.conf file.
func ParseAuthConf(data []byte) ([]Entry, error) {
	var (
		entries   []Entry
		cur       *Entry
		curLine   int
		haveLogin bool
		havePass  bool
		state     = wantKeyword
		stateLine int // line of the keyword that put us in a wanting state
	)
	finish := func() error {
		if cur == nil {
			return nil
		}
		if !havePass {
			return fmt.Errorf("auth.conf line %d: machine entry has no password", curLine)
		}
		entries = append(entries, *cur)
		cur = nil
		return nil
	}

	for i, toks := range splitLines(data) {
		lineNo := i + 1
		for _, tok := range toks {
			switch state {
			case wantMachine:
				e, err := parseMachine(tok)
				if err != nil {
					return nil, fmt.Errorf("auth.conf line %d: %w", lineNo, err)
				}
				cur, curLine, haveLogin, havePass = &e, lineNo, false, false
				state = wantKeyword
				continue
			case wantLogin:
				cur.Login, haveLogin, state = tok, true, wantKeyword
				continue
			case wantPassword:
				cur.Password, havePass, state = tok, true, wantKeyword
				continue
			}
			if strings.HasPrefix(tok, "#") {
				break // comment to the end of the line
			}
			switch {
			case tok == "machine":
				if err := finish(); err != nil {
					return nil, err
				}
				state, stateLine = wantMachine, lineNo
			case tok == "login" && cur != nil:
				if haveLogin {
					return nil, fmt.Errorf("auth.conf line %d: login given twice for one machine", lineNo)
				}
				state, stateLine = wantLogin, lineNo
			case tok == "password" && cur != nil:
				if havePass {
					return nil, fmt.Errorf("auth.conf line %d: password given twice for one machine", lineNo)
				}
				state, stateLine = wantPassword, lineNo
			case tok == "login" || tok == "password":
				return nil, fmt.Errorf("auth.conf line %d: %s before any machine", lineNo, tok)
			default:
				return nil, fmt.Errorf("auth.conf line %d: unknown token (expected machine, login or password)", lineNo)
			}
		}
	}
	if state != wantKeyword {
		return nil, fmt.Errorf("auth.conf line %d: keyword at end of file has no value", stateLine)
	}
	if err := finish(); err != nil {
		return nil, err
	}
	return entries, nil
}

// parseMachine parses the token after `machine`:
// [protocol://]host[:port][/path]. Errors never include the token.
func parseMachine(tok string) (Entry, error) {
	var e Entry
	rest := tok
	if k := strings.Index(rest, "://"); k >= 0 {
		e.Protocol = rest[:k]
		if e.Protocol == "" {
			return e, fmt.Errorf("machine has an empty protocol")
		}
		for i := 0; i < len(e.Protocol); i++ {
			if !isSchemeByte(e.Protocol[i]) {
				return e, fmt.Errorf("machine protocol has a character outside letters, digits, +, . and -")
			}
		}
		rest = rest[k+3:]
	}
	hostport := rest
	if k := strings.IndexByte(rest, '/'); k >= 0 {
		hostport, e.Path = rest[:k], rest[k:]
	}
	if strings.ContainsAny(hostport, "@[]") {
		return e, fmt.Errorf("machine host has a user name or an IPv6 literal, which is not supported")
	}
	host := hostport
	if k := strings.IndexByte(hostport, ':'); k >= 0 {
		host, e.Port = hostport[:k], hostport[k+1:]
		if e.Port == "" || strings.Trim(e.Port, "0123456789") != "" {
			return e, fmt.Errorf("machine port is not a number")
		}
	}
	if host == "" || strings.Contains(host, ":") {
		return e, fmt.Errorf("machine without a valid host")
	}
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 {
			return e, fmt.Errorf("machine host has a non-ASCII character")
		}
	}
	e.Host = strings.ToLower(host)
	return e, nil
}

func isSchemeByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '+' || c == '.' || c == '-'
}

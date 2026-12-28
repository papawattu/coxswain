/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package alerts

import (
	"regexp"
	"strings"
)

// RedactedMarker replaces a credential value the relay removes from an alert.
const RedactedMarker = "[REDACTED]"

// credValue is one credential value: it ends at whitespace, a quote, a
// backslash (a JSON- or shell-escaped quote) or a list separator.
const credValue = `[^\s"'\\,;]+`

var (
	// authHeaderRE matches an Authorization or Proxy-Authorization header in
	// any case, quoted or not, including git's -c http.extraHeader=... form
	// (KubeArmor joins argv with spaces, so the quoting is lost). Group 1 is
	// the header name and separator, group 2 the optional scheme with its
	// trailing space, group 3 the value. The scheme is one of the known HTTP
	// authentication schemes; for any other first word see redactAuthHeaders.
	authHeaderRE = regexp.MustCompile(`(?i)(\b(?:proxy-)?authorization\s*:\s*)((?:basic|bearer|digest|token|negotiate|ntlm|hoba|mutual|bot|apikey|aws4-hmac-sha256)\s+)?(` + credValue + `)`)
	// apiKeyHeaderRE matches the x-api-key and api-key headers in any case.
	apiKeyHeaderRE = regexp.MustCompile(`(?i)(\b(?:x-)?api-key\s*:\s*)(` + credValue + `)`)
	// urlUserinfoRE matches the userinfo of a URL (scheme://userinfo@host).
	urlUserinfoRE = regexp.MustCompile(`(?i)(\b[a-z][a-z0-9+.-]*://)([^/\s@"'\\]+)@`)
	// secretArgRE matches a long command argument that takes a secret, up to
	// its value (T-161). Group 1 is the quote in front of the argument, if any,
	// group 2 the separator: "=", or whitespace with the backslashes that
	// continue a shell line. A longer name (--password-file) does not match,
	// because the separator must follow the name.
	secretArgRE = regexp.MustCompile(`(?i)(\\?["'])?--(?:password|passwd|token|access-token|auth-token|api-key|secret|client-secret)(=|(?:\s|\\\r?\n)+)`)
	// argReferenceRE matches an argument value that is only a shell reference
	// ($VAR, ${VAR}, $(cmd)), with the quotes and punctuation around it.
	argReferenceRE = regexp.MustCompile(`^["'\\]*\$(?:\(|(?:[A-Za-z_]\w*|\{[A-Za-z_]\w*\})[^\w$]*$)`)
)

// RedactCredentials returns s with every credential value the relay knows
// how to find replaced by RedactedMarker (T-82). The header name and scheme
// are kept, so an audit line still shows what ran:
//
//	curl -H Authorization: Basic dXNlcjpwYXNz ...  ->  curl -H Authorization: Basic [REDACTED] ...
//	https://user:token@host/repo.git               ->  https://user:[REDACTED]@host/repo.git
//
// A value that is a shell expansion ("$AUTH", "$(cat ...)") is not a
// credential, only a reference to one, and is left as it is: the deliver and
// verify scripts build their headers that way, and the script text stays
// readable.
//
// The value of a long argument that takes a secret is replaced too (T-161,
// see redactSecretArgs):
//
//	tool login --password hunter2 --email a@b  ->  tool login --password [REDACTED] --email a@b
func RedactCredentials(s string) string {
	if s == "" {
		return s
	}
	s = redactAuthHeaders(s)
	s = apiKeyHeaderRE.ReplaceAllStringFunc(s, func(m string) string {
		g := apiKeyHeaderRE.FindStringSubmatch(m)
		if isShellExpansion(g[2]) {
			return m
		}
		return g[1] + RedactedMarker
	})
	s = urlUserinfoRE.ReplaceAllStringFunc(s, func(m string) string {
		g := urlUserinfoRE.FindStringSubmatch(m)
		info := g[2]
		if user, _, hasPass := strings.Cut(info, ":"); hasPass {
			if isShellExpansion(info[len(user)+1:]) {
				return m
			}
			return g[1] + user + ":" + RedactedMarker + "@"
		}
		if isShellExpansion(info) {
			return m
		}
		// A bare userinfo (https://<token>@host) is the token itself.
		return g[1] + RedactedMarker + "@"
	})
	return redactSecretArgs(s)
}

// redactSecretArgs replaces the value of every argument that secretArgRE
// matches, in the forms "--name VALUE" and "--name=VALUE".
func redactSecretArgs(s string) string {
	var b strings.Builder
	for {
		m := secretArgRE.FindStringSubmatchIndex(s)
		if m == nil {
			b.WriteString(s)
			return b.String()
		}
		sepStart, valueStart := m[4], m[5]
		hasEquals := s[sepStart] == '='
		quote := ""
		if hasEquals && m[2] >= 0 {
			quote = s[m[2]:m[3]]
		}
		value, valueQuote := secretArgValue(quote, s[valueStart:])
		// In "--password --email x" the password has no value.
		isNextArg := !hasEquals && strings.HasPrefix(value, "-")
		if isNextArg || strings.Trim(value, `"'\`) == "" || argReferenceRE.MatchString(value) {
			// Go on at the separator, because it can stand in front of the next
			// argument that takes a secret.
			b.WriteString(s[:sepStart])
			s = s[sepStart:]
			continue
		}
		b.WriteString(s[:valueStart] + valueQuote + RedactedMarker + valueQuote)
		s = s[valueStart+len(value):]
	}
}

// secretArgValue returns the argument value at the start of rest, with its
// quotes, and the kind of quote around it. argQuote is the quote in front of
// the argument's name: in "--password=a b" it ends the value.
//
// KubeArmor joins argv with spaces, so without quotes a value is one word.
func secretArgValue(argQuote, rest string) (value, quote string) {
	if argQuote != "" {
		if n := closingQuote(rest, argQuote); n > 0 {
			return rest[:n], ""
		}
	}
	for _, q := range []string{`\"`, `\'`, `"`, `'`} {
		text, ok := strings.CutPrefix(rest, q)
		if !ok {
			continue
		}
		if n := closingQuote(text, q); n >= 0 {
			end := len(q) + n + len(q)
			// Text that touches the closing quote belongs to the value.
			return rest[:end+wordLen(rest[end:])], q
		}
	}
	return rest[:wordLen(rest)], ""
}

// closingQuote returns the index of the quote that closes s, or -1. In double
// quotes a backslash escapes the next character.
func closingQuote(s, quote string) int {
	if quote != `"` {
		return strings.Index(s, quote)
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			return i
		}
	}
	return -1
}

// wordLen returns the length of the text in front of the first space.
func wordLen(s string) int {
	if i := strings.IndexAny(s, " \t\r\n\f"); i >= 0 {
		return i
	}
	return len(s)
}

// nextTokenRE matches the whitespace and token after an unknown scheme word.
var nextTokenRE = regexp.MustCompile(`^\s+(` + credValue + `)`)

// schemeShapedRE matches a word that could be an authentication scheme name
// (letters only), as opposed to an encoded or random value.
var schemeShapedRE = regexp.MustCompile(`^[A-Za-z]+$`)

// redactAuthHeaders redacts every Authorization/Proxy-Authorization value in
// s. With a known scheme the scheme is kept. Otherwise the first word is the
// value — unless it is scheme-shaped (letters only) and another token follows,
// in which case it may be an unknown scheme, and both words are replaced by
// one marker: the value is never left behind its scheme's name.
func redactAuthHeaders(s string) string {
	var b strings.Builder
	last := 0
	for _, m := range authHeaderRE.FindAllStringSubmatchIndex(s, -1) {
		if m[0] < last {
			continue
		}
		prefix, scheme := s[m[2]:m[3]], ""
		if m[4] >= 0 {
			scheme = s[m[4]:m[5]]
		}
		value := s[m[6]:m[7]]
		end := m[7]
		if isShellExpansion(value) {
			continue
		}
		if scheme == "" && schemeShapedRE.MatchString(value) {
			if n := nextTokenRE.FindStringSubmatchIndex(s[end:]); n != nil && !isShellExpansion(s[end+n[2]:end+n[3]]) {
				end += n[1]
			}
		}
		b.WriteString(s[last:m[0]])
		b.WriteString(prefix + scheme + RedactedMarker)
		last = end
	}
	b.WriteString(s[last:])
	return b.String()
}

// isShellExpansion reports whether v is a shell reference ($VAR, ${VAR},
// $(cmd)) rather than a literal value.
func isShellExpansion(v string) bool {
	return strings.HasPrefix(v, "$")
}

// redactAlert removes credential values from every free-text field of an
// alert before it reaches any sink: the audit line, the Record and learn
// summary, and the holder's latest target (which the Loop's condition
// message and Events quote).
func redactAlert(al Alert) Alert {
	al.Action = RedactCredentials(al.Action)
	al.Target = RedactCredentials(al.Target)
	al.Detail = RedactCredentials(al.Detail)
	return al
}

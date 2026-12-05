package pulse

import (
	"fmt"
	"regexp"
	"strings"
)

// compilePattern compiles a PHP regular expression with its delimiters, such
// as "#^/api#" or "/^illuminate:/i", into a Go regular expression. The
// modifiers i, m, s and U carry over; u is dropped, since Go's patterns are
// always UTF-8.
func compilePattern(pattern string) (*regexp.Regexp, error) {
	pattern = strings.TrimLeft(pattern, " \t\r\n")
	if pattern == "" {
		return nil, fmt.Errorf("pulse: the pattern is empty: give one with delimiters, such as #^/api#")
	}
	open := pattern[0]
	if isAlphanumeric(open) || open == '\\' {
		return nil, fmt.Errorf("pulse: the pattern %q has no delimiters: write it as PHP does, such as #^/api#", pattern)
	}
	closing := open
	switch open {
	case '(':
		closing = ')'
	case '[':
		closing = ']'
	case '{':
		closing = '}'
	case '<':
		closing = '>'
	}
	end := strings.LastIndexByte(pattern, closing)
	if end <= 0 {
		return nil, fmt.Errorf("pulse: the pattern %q has no ending delimiter %q", pattern, closing)
	}

	var flags strings.Builder
	for _, modifier := range pattern[end+1:] {
		switch modifier {
		case 'i', 'm', 's', 'U':
			flags.WriteRune(modifier)
		case 'u', 'D', '\n', '\r', ' ':
		default:
			return nil, fmt.Errorf("pulse: the pattern %q has the modifier %q, which Go's patterns don't support", pattern, modifier)
		}
	}
	body := pattern[1:end]
	if flags.Len() > 0 {
		body = "(?" + flags.String() + ")" + body
	}

	compiled, err := regexp.Compile(body)
	if err != nil {
		return nil, fmt.Errorf("pulse: the pattern %q isn't valid: %w", pattern, err)
	}

	return compiled, nil
}

func isAlphanumeric(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// patterns are compiled Ignores patterns.
type patterns []*regexp.Regexp

func compilePatterns(sources []string) (patterns, error) {
	compiled := make(patterns, 0, len(sources))
	for _, source := range sources {
		re, err := compilePattern(source)
		if err != nil {
			return nil, err
		}
		compiled = append(compiled, re)
	}

	return compiled, nil
}

// match reports whether any pattern matches value, as PHP's Ignores does.
func (p patterns) match(value string) bool {
	for _, re := range p {
		if re.MatchString(value) {
			return true
		}
	}

	return false
}

// threshold is a compiled [Threshold].
type threshold struct {
	fallback int
	custom   []compiledThreshold
}

type compiledThreshold struct {
	pattern      *regexp.Regexp
	milliseconds int
}

func compileThreshold(t Threshold) (threshold, error) {
	compiled := threshold{fallback: t.Default}
	for _, custom := range t.Patterns {
		if custom.Pattern == "default" {
			compiled.fallback = custom.Milliseconds

			continue
		}
		re, err := compilePattern(custom.Pattern)
		if err != nil {
			return threshold{}, err
		}
		compiled.custom = append(compiled.custom, compiledThreshold{pattern: re, milliseconds: custom.Milliseconds})
	}

	return compiled, nil
}

// of returns the threshold of key, in milliseconds.
func (t threshold) of(key string) int {
	for _, custom := range t.custom {
		if custom.pattern.MatchString(key) {
			return custom.milliseconds
		}
	}

	return t.fallback
}

// under reports whether duration, in milliseconds, is under key's threshold.
func (t threshold) under(duration int64, key string) bool {
	return duration < int64(t.of(key))
}

// groups are compiled [Group]s.
type groups []compiledGroup

type compiledGroup struct {
	pattern     *regexp.Regexp
	replacement string
}

func compileGroups(sources []Group) (groups, error) {
	compiled := make(groups, 0, len(sources))
	for _, group := range sources {
		re, err := compilePattern(group.Pattern)
		if err != nil {
			return nil, err
		}
		compiled = append(compiled, compiledGroup{pattern: re, replacement: goReplacement(group.Replacement)})
	}

	return compiled, nil
}

// goReplacement turns a preg_replace replacement, which refers to groups as
// \1, $1 or ${1}, into one for Go's ReplaceAllString, which writes ${1} and
// $$ for a dollar sign.
func goReplacement(php string) string {
	var out strings.Builder
	for i := 0; i < len(php); i++ {
		c := php[i]
		if c != '\\' && c != '$' {
			out.WriteByte(c)

			continue
		}
		j := i + 1
		braced := c == '$' && j < len(php) && php[j] == '{'
		if braced {
			j++
		}
		start := j
		for j < len(php) && php[j] >= '0' && php[j] <= '9' {
			j++
		}
		if j == start || braced && (j >= len(php) || php[j] != '}') {
			if c == '$' {
				out.WriteString("$$")
			} else {
				out.WriteByte(c)
			}

			continue
		}
		out.WriteString("${" + php[start:j] + "}")
		if braced {
			j++
		}
		i = j - 1
	}

	return out.String()
}

// apply returns value renamed by the first group whose pattern matches it, as
// PHP's Groups does.
func (g groups) apply(value string) string {
	for _, group := range g {
		if group.pattern.MatchString(value) {
			return group.pattern.ReplaceAllString(value, group.replacement)
		}
	}

	return value
}

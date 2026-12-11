package providerpin

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	entryStart = regexp.MustCompile(`([A-Za-z_][\w-]*)\s*=\s*([{"])`)
	attribute  = regexp.MustCompile(`(source|version)\s*=\s*"([^"]*)"`)
	headerExpr = regexp.MustCompile(`required_providers\s*\{`)
)

// requirement is one entry of a required_providers block.
type requirement struct {
	// Source is the declared source address, empty when the entry has none.
	Source string
	// Version is the declared version constraint, empty when the entry has none.
	Version string
	// HasVersion records whether a version constraint was declared at all.
	HasVersion bool
}

// stripComments removes #, // and /* */ comments while keeping string literals intact.
func stripComments(text string) string {
	var out strings.Builder
	inString := false
	for i := 0; i < len(text); i++ {
		ch := text[i]
		switch {
		case inString:
			out.WriteByte(ch)
			if ch == '\\' && i+1 < len(text) {
				i++
				out.WriteByte(text[i])
			} else if ch == '"' {
				inString = false
			}
		case ch == '"':
			inString = true
			out.WriteByte(ch)
		case ch == '#' || strings.HasPrefix(text[i:], "//"):
			for i < len(text) && text[i] != '\n' {
				i++
			}
			if i < len(text) {
				out.WriteByte('\n')
			}
		case strings.HasPrefix(text[i:], "/*"):
			end := strings.Index(text[i+2:], "*/")
			if end == -1 {
				return out.String()
			}
			i += end + 3
		default:
			out.WriteByte(ch)
		}
	}
	return out.String()
}

// matchingBrace returns the index of the brace closing the one at open, or -1.
func matchingBrace(text string, open int) int {
	depth := 0
	inString := false
	for i := open; i < len(text); i++ {
		ch := text[i]
		switch {
		case inString:
			if ch == '\\' {
				i++
			} else if ch == '"' {
				inString = false
			}
		case ch == '"':
			inString = true
		case ch == '{':
			depth++
		case ch == '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// parseRequiredProviders maps each local provider name to its declared requirement
// for every required_providers block in the HCL text.
func parseRequiredProviders(hcl string) (map[string]requirement, error) {
	text := stripComments(hcl)
	providers := map[string]requirement{}
	for _, header := range headerExpr.FindAllStringIndex(text, -1) {
		start := header[1] - 1
		end := matchingBrace(text, start)
		if end == -1 {
			return nil, fmt.Errorf("unterminated required_providers block")
		}
		body := text[start+1 : end]
		pos := 0
		for pos < len(body) {
			loc := entryStart.FindStringSubmatchIndex(body[pos:])
			if loc == nil {
				break
			}
			name := body[pos+loc[2] : pos+loc[3]]
			opener := body[pos+loc[4] : pos+loc[5]]
			valueStart := pos + loc[1]
			if opener == `"` {
				closeIdx := strings.Index(body[valueStart:], `"`)
				if closeIdx == -1 {
					return nil, fmt.Errorf("unterminated string for provider %q in required_providers", name)
				}
				providers[name] = requirement{Version: body[valueStart : valueStart+closeIdx], HasVersion: true}
				pos = valueStart + closeIdx + 1
				continue
			}
			closeIdx := matchingBrace(body, valueStart-1)
			if closeIdx == -1 {
				return nil, fmt.Errorf("unterminated block for provider %q in required_providers", name)
			}
			req := requirement{}
			for _, match := range attribute.FindAllStringSubmatch(body[valueStart:closeIdx], -1) {
				if match[1] == "source" {
					req.Source = match[2]
				} else {
					req.Version = match[2]
					req.HasVersion = true
				}
			}
			providers[name] = req
			pos = closeIdx + 1
		}
	}
	return providers, nil
}

// providerAddress normalises a required_providers entry to a namespace/name address.
func providerAddress(name, source string) string {
	if source == "" {
		return "hashicorp/" + name
	}
	parts := strings.Split(source, "/")
	if len(parts) < 2 {
		return source
	}
	return strings.Join(parts[len(parts)-2:], "/")
}

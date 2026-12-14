package logparsingpipeline

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Clean-room Grok pattern library using Go RE2-compatible regular expressions.
var builtinGrokPatterns = map[string]string{
	"USERNAME":          `[a-zA-Z0-9._-]+`,
	"USER":              `%{USERNAME}`,
	"EMAILLOCALPART":    `[a-zA-Z0-9_.+-]+`,
	"EMAILADDRESS":      `%{EMAILLOCALPART}@%{HOSTNAME}`,
	"INT":               `(?:[+-]?(?:[0-9]+))`,
	"BASE10NUM":         `(?:[+-]?(?:(?:[0-9]+(?:\.[0-9]+)?)|(?:\.[0-9]+)))`,
	"NUMBER":            `(?:%{BASE10NUM})`,
	"BASE16NUM":         `(?:0[xX])?[0-9a-fA-F]+`,
	"POSINT":            `\b(?:[1-9][0-9]*)\b`,
	"NONNEGINT":         `\b(?:[0-9]+)\b`,
	"WORD":              `\b\w+\b`,
	"NOTSPACE":          `\S+`,
	"SPACE":             `\s*`,
	"DATA":              `.*?`,
	"GREEDYDATA":        `.*`,
	"QUOTEDSTRING":      `"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'`,
	"QS":                `%{QUOTEDSTRING}`,
	"UUID":              `[A-Fa-f0-9]{8}-(?:[A-Fa-f0-9]{4}-){3}[A-Fa-f0-9]{12}`,
	"MAC":               `(?:[A-Fa-f0-9]{2}[:-]){5}[A-Fa-f0-9]{2}`,
	"IPV4":              `(?:(?:25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)\.){3}(?:25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)`,
	"IPV6":              `(?:[0-9A-Fa-f]{1,4}:){7}[0-9A-Fa-f]{1,4}|(?:[0-9A-Fa-f]{1,4}:){1,7}:|:(?::[0-9A-Fa-f]{1,4}){1,7}|::`,
	"IP":                `(?:%{IPV6}|%{IPV4})`,
	"HOSTNAME":          `\b(?:[0-9A-Za-z][0-9A-Za-z-]{0,62})(?:\.(?:[0-9A-Za-z][0-9A-Za-z-]{0,62}))*\.?\b`,
	"IPORHOST":          `(?:%{IP}|%{HOSTNAME})`,
	"HOSTPORT":          `%{IPORHOST}:%{POSINT}`,
	"UNIXPATH":          `(?:/[\w_%!$@:.,~-]+/?)+`,
	"PATH":              `%{UNIXPATH}`,
	"URIPROTO":          `[A-Za-z][A-Za-z0-9+.-]*`,
	"URIHOST":           `%{IPORHOST}(?::%{POSINT})?`,
	"URIPATH":           `(?:/[A-Za-z0-9$.+!*'(){},~:;=@#%_\-]*)+`,
	"URIPARAM":          `\?[A-Za-z0-9$.+!*'|(){},~@#%&/=:;_?\-\[\]<>]*`,
	"URIPATHPARAM":      `%{URIPATH}(?:%{URIPARAM})?`,
	"URI":               `%{URIPROTO}://(?:%{USER}(?::[^@]*)?@)?(?:%{URIHOST})?(?:%{URIPATHPARAM})?`,
	"MONTH":             `\b(?:Jan(?:uary|uar)?|Feb(?:ruary|ruar)?|M(?:a|ä)?r(?:ch|z)?|Apr(?:il)?|Ma(?:y|i)?|Jun(?:e|i)?|Jul(?:y)?|Aug(?:ust)?|Sep(?:tember)?|O(?:c|k)?t(?:ober)?|Nov(?:ember)?|De(?:c|z)(?:ember)?)\b`,
	"MONTHNUM":          `(?:0?[1-9]|1[0-2])`,
	"MONTHNUM2":         `(?:0[1-9]|1[0-2])`,
	"MONTHDAY":          `(?:(?:0[1-9])|(?:[12][0-9])|(?:3[01])|[1-9])`,
	"DAY":               `(?:Mon(?:day)?|Tue(?:sday)?|Wed(?:nesday)?|Thu(?:rsday)?|Fri(?:day)?|Sat(?:urday)?|Sun(?:day)?)`,
	"YEAR":              `[0-9]{2,4}`,
	"HOUR":              `(?:2[0123]|[01]?[0-9])`,
	"MINUTE":            `(?:[0-5][0-9])`,
	"SECOND":            `(?:(?:[0-5]?[0-9]|60)(?:[:.,][0-9]+)?)`,
	"TIME":              `%{HOUR}:%{MINUTE}(?::%{SECOND})`,
	"DATE_US":           `%{MONTHNUM}[/-]%{MONTHDAY}[/-]%{YEAR}`,
	"DATE_EU":           `%{MONTHDAY}[./-]%{MONTHNUM}[./-]%{YEAR}`,
	"ISO8601_TIMEZONE":  `(?:Z|[+-]%{HOUR}(?::?%{MINUTE}))`,
	"ISO8601_SECOND":    `(?:%{SECOND}|60)`,
	"TIMESTAMP_ISO8601": `%{YEAR}-%{MONTHNUM}-%{MONTHDAY}[T ]%{HOUR}:?%{MINUTE}(?::?%{SECOND})?%{ISO8601_TIMEZONE}?`,
	"DATE":              `%{DATE_US}|%{DATE_EU}`,
	"DATESTAMP":         `%{DATE}[- ]%{TIME}`,
	"TZ":                `(?:[A-Z]{2,5})`,
	"SYSLOGTIMESTAMP":   `%{MONTH} +%{MONTHDAY} %{TIME}`,
	"HTTPDATE":          `%{MONTHDAY}/%{MONTH}/%{YEAR}:%{TIME} %{INT}`,
	"LOGLEVEL":          `(?:[Aa]lert|ALERT|[Tt]race|TRACE|[Dd]ebug|DEBUG|[Nn]otice|NOTICE|[Ii]nfo|INFO|[Ww]arn(?:ing)?|WARN(?:ING)?|[Ee]rr(?:or)?|ERR(?:OR)?|[Cc]rit(?:ical)?|CRIT(?:ICAL)?|[Ff]atal|FATAL|[Ss]evere|SEVERE|EMERG(?:ENCY)?|[Ee]merg(?:ency)?)`,
	"COMMONAPACHELOG":   `%{IPORHOST:clientip} %{HTTPDUSER:ident} %{HTTPDUSER:auth} \[%{HTTPDATE:timestamp}\] "(?:%{WORD:verb} %{NOTSPACE:request}(?: HTTP/%{NUMBER:httpversion})?|%{DATA:rawrequest})" %{NUMBER:response} (?:%{NUMBER:bytes}|-)`,
	"COMBINEDAPACHELOG": `%{COMMONAPACHELOG} %{QS:referrer} %{QS:agent}`,
	"HTTPDUSER":         `%{EMAILADDRESS}|%{USER}|-`,
}

var grokTokenRe = regexp.MustCompile(`%\{([A-Z0-9_]+)(?::([A-Za-z0-9_.-]+)(?::([A-Za-z]+))?)?\}`)

type compiledGrok struct {
	re        *regexp.Regexp
	fieldType map[string]string
}

func compileGrok(pattern string) (*compiledGrok, error) {
	fieldTypes := map[string]string{}
	expanded, err := expandGrokPattern(pattern, fieldTypes, 0)
	if err != nil {
		return nil, err
	}
	re, err := regexp.Compile(expanded)
	if err != nil {
		return nil, fmt.Errorf("invalid grok pattern %q: %w", pattern, err)
	}
	return &compiledGrok{re: re, fieldType: fieldTypes}, nil
}

func expandGrokPattern(pattern string, fieldTypes map[string]string, depth int) (string, error) {
	if depth > 20 {
		return "", fmt.Errorf("grok pattern recursion limit exceeded")
	}
	var expandErr error
	result := grokTokenRe.ReplaceAllStringFunc(pattern, func(tok string) string {
		if expandErr != nil {
			return tok
		}
		parts := grokTokenRe.FindStringSubmatch(tok)
		patName := parts[1]
		fieldName := parts[2]
		castType := parts[3]

		rawSub, ok := builtinGrokPatterns[patName]
		if !ok {
			expandErr = fmt.Errorf("unknown grok pattern %q", patName)
			return tok
		}
		sub, err := expandGrokPattern(rawSub, fieldTypes, depth+1)
		if err != nil {
			expandErr = err
			return tok
		}
		if fieldName != "" {
			if castType != "" {
				fieldTypes[fieldName] = strings.ToLower(castType)
			}
			// Go RE2 named group identifiers allow [A-Za-z0-9_]; encode dots if any.
			groupName := strings.ReplaceAll(fieldName, ".", "__dot__")
			groupName = strings.ReplaceAll(groupName, "-", "__dash__")
			return fmt.Sprintf("(?P<%s>%s)", groupName, sub)
		}
		return fmt.Sprintf("(?:%s)", sub)
	})
	if expandErr != nil {
		return "", expandErr
	}
	return result, nil
}

func (g *compiledGrok) parse(input string) (map[string]any, bool) {
	matches := g.re.FindStringSubmatch(input)
	if matches == nil {
		return nil, false
	}
	out := map[string]any{}
	for idx, name := range g.re.SubexpNames() {
		if idx == 0 || name == "" {
			continue
		}
		fieldName := strings.ReplaceAll(name, "__dot__", ".")
		fieldName = strings.ReplaceAll(fieldName, "__dash__", "-")
		raw := matches[idx]
		switch g.fieldType[fieldName] {
		case "int":
			if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
				out[fieldName] = v
			} else {
				out[fieldName] = raw
			}
		case "float":
			if v, err := strconv.ParseFloat(raw, 64); err == nil {
				out[fieldName] = v
			} else {
				out[fieldName] = raw
			}
		case "bool":
			if v, err := strconv.ParseBool(raw); err == nil {
				out[fieldName] = v
			} else {
				out[fieldName] = raw
			}
		default:
			out[fieldName] = raw
		}
	}
	return out, true
}

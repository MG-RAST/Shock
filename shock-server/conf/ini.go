package conf

import (
	"errors"
	"strconv"
	"strings"

	"gopkg.in/ini.v1"
)

// INI is a parsed configuration file. It keeps the rules of the goconfig
// parser Shock used before go-ini:
//   - "=" or ":" separate key and value
//   - # and ; start a comment at the beginning of a line, or inside a value
//     when preceded by a space or tab
//   - indented lines continue the previous value (indentation is trimmed)
//   - %(name)s is replaced by key "name" from the same section or [DEFAULT];
//     otherwise keys in [DEFAULT] are not visible from other sections
//   - quotes around values are kept as written
//   - booleans accept t/true/y/yes/on/1 and f/false/n/no/off/0 in any case
//
// Unlike goconfig, lines starting with "rem" are not comments.
type INI struct {
	f *ini.File
}

var iniOptions = ini.LoadOptions{
	SpaceBeforeInlineComment:   true,
	AllowPythonMultilineValues: true,
	PreserveSurroundedQuote:    true,
}

// ReadINI parses the file at path.
func ReadINI(path string) (*INI, error) {
	f, err := ini.LoadSources(iniOptions, path)
	if err != nil {
		return nil, err
	}
	return &INI{f: f}, nil
}

// NewINI returns an empty configuration.
func NewINI() *INI {
	return &INI{f: ini.Empty(iniOptions)}
}

func (c *INI) key(section, key string) *ini.Key {
	if s, err := c.f.GetSection(section); err == nil {
		if k, err := s.GetKey(key); err == nil {
			return k
		}
	}
	return nil
}

// Has reports whether key is set in section.
func (c *INI) Has(section, key string) bool {
	return c.key(section, key) != nil
}

// String returns the value of key, with %(name)s references expanded.
func (c *INI) String(section, key string) (string, error) {
	k := c.key(section, key)
	if k == nil {
		return "", errors.New("option not found: [" + section + "] " + key)
	}
	v := k.String()
	for _, c := range []string{"\t#", "\t;"} { // go-ini only knows " #" and " ;"
		if i := strings.Index(v, c); i != -1 {
			v = strings.TrimSpace(v[:i])
		}
	}
	if strings.Contains(v, "\n") {
		lines := strings.Split(v, "\n")
		for i := range lines {
			lines[i] = strings.TrimSpace(lines[i])
		}
		v = strings.Join(lines, "\n")
	}
	return v, nil
}

// Int returns the value of key as an int.
func (c *INI) Int(section, key string) (int, error) {
	v, err := c.String(section, key)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(v)
}

var iniBools = map[string]bool{
	"t": true, "true": true, "y": true, "yes": true, "on": true, "1": true,
	"f": false, "false": false, "n": false, "no": false, "off": false, "0": false,
}

// Bool returns the value of key as a bool.
func (c *INI) Bool(section, key string) (bool, error) {
	v, err := c.String(section, key)
	if err != nil {
		return false, err
	}
	b, ok := iniBools[strings.ToLower(v)]
	if !ok {
		return false, errors.New("could not parse bool: [" + section + "] " + key + "=" + v)
	}
	return b, nil
}

// Keys returns the key names of section in file order.
func (c *INI) Keys(section string) []string {
	if s, err := c.f.GetSection(section); err == nil {
		return s.KeyStrings()
	}
	return nil
}

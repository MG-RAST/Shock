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
//   - leading whitespace is ignored, so indented lines are ordinary keys,
//     comments or blank lines
//   - %(name)s is replaced by key "name" from the same section or [DEFAULT];
//     otherwise keys in [DEFAULT] are not visible from other sections
//   - quotes around values are kept as written
//   - booleans accept t/true/y/yes/on/1 and f/false/n/no/off/0 in any case
//
// Differences from goconfig (see docs/configuration.md):
//   - lines starting with "rem" are not comments
//   - a line without "=" or ":" (goconfig appended it to the previous value)
//     is an error
//   - a value starting with ` or """ is quoted: the quotes are removed and the
//     value may span lines up to the closing quote; without one the file
//     fails to load
type INI struct {
	f *ini.File
}

var iniOptions = ini.LoadOptions{
	SpaceBeforeInlineComment: true,
	PreserveSurroundedQuote:  true,
	IgnoreContinuation:       true, // a trailing \ is part of the value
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

// Sections returns the section names in file order. The implicit [DEFAULT]
// section is included.
func (c *INI) Sections() []string {
	return c.f.SectionStrings()
}

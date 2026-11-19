package pathelem

import "strings"

// Component reduces one id to a single safe path element. Anything that is not
// an unreserved URL character becomes an underscore, which can collide — two
// channels named "a/b" and "a_b" would share a directory — so the id keeps its
// own characters wherever they are already safe. The collision is refused where
// a configuration is loaded (internal/config), which asks this same function, so
// a node never starts with two ids that share one.
func Component(id string) string {
	if id == "" {
		return "_"
	}
	cleaned := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.':
			return r
		default:
			return '_'
		}
	}, id)
	// "." and ".." are the two components that would mean something other than
	// a name to the filesystem, and both survive the map above untouched.
	if cleaned == "." || cleaned == ".." {
		return strings.ReplaceAll(cleaned, ".", "_")
	}
	return cleaned
}

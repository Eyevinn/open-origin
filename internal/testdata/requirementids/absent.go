// Package absent declares requirementID but never declares notRequirements at
// all. The extractor must fail on this file rather than return an empty
// list: an empty result here would make this fixture compare as trivially
// equal to any other file that also failed to declare the variable, which is
// exactly the vacuous-pass failure mode the self-test exists to rule out.
package absent

import "regexp"

var requirementID = regexp.MustCompile(`\b([A-Z][A-Z0-9]{1,7})-\d{1,4}\b`)

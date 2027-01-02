// Added by Berth; not part of upstream Coraza.

package plugins

import "github.com/corazawaf/coraza/v3/internal/operators"

// SetRxFilter sets the quick test @rx makes before it runs a pattern: false means no match. Call
// it before a rule is compiled.
func SetRxFilter(f func(pattern string) func(value string) bool) { operators.RxFilter = f }

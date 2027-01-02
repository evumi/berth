// Added by Berth; not part of upstream Coraza.

package coraza

import _ "embed"

// RecommendedConfig is upstream's coraza.conf-recommended.
//
//go:embed coraza.conf-recommended
var RecommendedConfig string

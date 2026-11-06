package analytics

import (
	"fmt"
	"regexp"
	"time"
	// The panel image has no zoneinfo; without it every zone but UTC would be refused.
	_ "time/tzdata"

	"github.com/evumi/berth/internal/core"
)

var timezoneRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+){0,2}$`)

// ValidTimezone returns tz when it is an IANA zone name and "" when tz is empty. Evumi defaults a
// site created without one to UTC, so a site in Asia/Shanghai would chart every visit 8 h early.
func ValidTimezone(tz string) (string, error) {
	if tz == "" {
		return "", nil
	}
	if len(tz) > 64 || tz == "Local" || !timezoneRE.MatchString(tz) {
		return "", fmt.Errorf("timezone: %w", core.ErrInvalid)
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return "", fmt.Errorf("timezone: %w", core.ErrInvalid)
	}
	return tz, nil
}

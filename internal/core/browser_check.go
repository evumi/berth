package core

import "time"

// What the browser check counts per environment and hour. Counts only: nothing says who.
const (
	// CheckPages are the page views the check looked at: what the others are a share of.
	CheckPages = "pages"
	// What was asked for (or refused, a request that cannot show a page).
	CheckLight   = "light"
	CheckFull    = "full"
	CheckRefused = "refused"
	// What adaptive "observe" would have asked for or refused.
	CheckWouldLight  = "would_light"
	CheckWouldFull   = "would_full"
	CheckWouldRefuse = "would_refuse"
	// What became of the answers.
	CheckPassedLight = "passed_light"
	CheckPassedFull  = "passed_full"
	CheckFailed      = "failed"
	// CheckObserved are the page views that "observe" looked at: what would_* is a share of.
	CheckObserved = "observed"
)

// CheckKinds are all of them, in a fixed order.
func CheckKinds() []string {
	return []string{CheckPages, CheckLight, CheckFull, CheckRefused, CheckWouldLight, CheckWouldFull, CheckWouldRefuse, CheckPassedLight, CheckPassedFull, CheckFailed, CheckObserved}
}

// BrowserCheckCount is one kind's count of an environment in an hour (UTC).
type BrowserCheckCount struct {
	OrgID         string
	EnvironmentID string
	Hour          time.Time
	Kind          string
	Count         int64
}

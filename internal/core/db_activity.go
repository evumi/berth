package core

// ProxyActivity is what the read-only DatabaseControl operation proxy_activity reports about one
// PgBouncer: the transactions a PAUSE of it would wait for. The agent returns it as JSON in
// DatabaseControlResult.position. It never holds a statement, a client address, a role or a lock.
type ProxyActivity struct {
	// Paused: a PAUSE is already in force (an earlier operation left it).
	Paused bool `json:"paused,omitempty"`
	// Hidden counts bound server connections whose transaction the database user may not see.
	Hidden int `json:"hidden,omitempty"`
	// Transactions groups the open transactions by database and phase.
	Transactions []ProxyTransactions `json:"transactions,omitempty"`
}

// ProxyTransactions is the open transactions of one database in one phase.
type ProxyTransactions struct {
	Database string `json:"database"`
	// Phase is "active", "idle in transaction" or "idle in transaction (aborted)".
	Phase string `json:"phase"`
	Count int    `json:"count"`
	// OldestSeconds is how long ago the oldest one began (never the connection's age).
	OldestSeconds int64 `json:"oldest_seconds"`
}

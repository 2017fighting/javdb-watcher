package store

import "time"

const (
	SourceJavDBMagnet  = "javdb_magnet"
	SourceMTeamTorrent = "mteam_torrent"

	StatePending   = "pending"
	StateHandedOff = "handed_off"
	StateFailed    = "failed"

	SkipReasonCompilation = "compilation"
	SkipReasonLongForm    = "long_form"
)

type Task struct {
	MovieID        string
	Number         string
	SubscriptionID *int64
	CreatedAt      time.Time
}

type Version struct {
	Infohash            string
	MovieID             string
	Source              string
	State               string
	Attempts            int
	LastError           string
	NextAttemptAt       *time.Time
	ListRemovalPending  bool
	ListRemovalAttempts int
	Payload             []byte
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

type Subscription struct {
	ID             int64
	ActressActorID string
	Note           string
	FloorDate      time.Time
	Enabled        bool
	CreatedAt      time.Time
}

type SubscriptionSkip struct {
	ID             int64
	SubscriptionID int64
	MovieID        string
	Number         string
	Title          string
	ReleaseDate    *time.Time
	Reason         string
	SkippedAt      time.Time
}

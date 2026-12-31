package worker_types

import (
	"github.com/riverqueue/river"
)

const QueueCountJobKind = "QueueCountJob"

type QueueCountJobArgs struct{}

func (args QueueCountJobArgs) Kind() string {
	return QueueCountJobKind
}

func (args QueueCountJobArgs) InsertOpts() river.InsertOpts {
	// since this runs every minute we only need a single attempt
	return river.InsertOpts{MaxAttempts: 1}
}

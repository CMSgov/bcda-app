package worker_types

const QueueCountJobKind = "QueueCountJob"

type QueueCountJobArgs struct {
}

func (args QueueCountJobArgs) Kind() string {
	return QueueCountJobKind
}

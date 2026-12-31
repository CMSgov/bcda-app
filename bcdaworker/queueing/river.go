/*
Package queueing implements "job" processing for bulk export requests

Job Processing (ie a client's data/bulk export request) is handled by RiverQueue and consists of the following components:
1. PrepareJob/PrepareSharedJob: Handles logic dedicated to creating subjobs.
2. ProcessJob: Subjob, handles the processing of a group of benes using the params to query BFD and write to storage.
3. CleanupJob: Handles cleaning up old/archived bulk export job files.
4. QueueCountJob: Handles updating the job queue count metric in Cloudwatch which manages worker instance scaling.

There are three workers for each step above; they are assigned a "kind" of work and do that work only.

When a request comes in, the PrepareWorker will divide the steps into multiple pieces to be worked,
depending on the number of beneficiaries and resources requested. Each of those pieces will enqueue a new Job which will be picked up by a jobProcessWorker.

Jobs are written to the application database. Jobs contain set of keys, which are generated in step 2 and then made available for the consumer that made the request.
*/
package queueing

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/CMSgov/bcda-app/bcda/database"
	"github.com/CMSgov/bcda-app/bcda/service"
	"github.com/CMSgov/bcda-app/bcdaworker/queueing/worker_types"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/robfig/cron/v3"
	"github.com/slack-go/slack"
)

type Notifier interface {
	PostMessageContext(context.Context, string, ...slack.MsgOption) (string, string, error)
}

func CreateRiverClient(logger *slog.Logger, db *sql.DB, numWorkers int, cfg service.Config) *river.Client[pgx.Tx] {
	pool := database.ConnectPool()
	workers := river.NewWorkers()
	prepareWorker, err := NewPrepareJobWorker(db, pool, cfg)
	if err != nil {
		panic(err)
	}
	prepareSharedWorker, err := NewPrepareSharedJobWorker(db, pool, cfg)
	if err != nil {
		panic(err)
	}
	river.AddWorker(workers, &JobWorker{db: db, cfg: cfg})
	river.AddWorker(workers, NewCleanupJobWorker(db))
	river.AddWorker(workers, &QueueCountJobWorker{db: db})
	river.AddWorker(workers, prepareWorker)
	river.AddWorker(workers, prepareSharedWorker)

	cleanupSchedule, err := cron.ParseStandard("0 11,23 * * *") // twice a day, 11am and 11pm
	if err != nil {
		panic("Invalid cron cleanupSchedule")
	}

	queueCountSchedule, err := cron.ParseStandard("* * * * *") // once a minute
	if err != nil {
		panic("Invalid cron queueCountSchedule")
	}

	periodicJobs := []*river.PeriodicJob{
		river.NewPeriodicJob(
			cleanupSchedule,
			func() (river.JobArgs, *river.InsertOpts) {
				return worker_types.CleanupJobArgs{}, &river.InsertOpts{Priority: 2}
			},
			&river.PeriodicJobOpts{},
		),
		river.NewPeriodicJob(
			queueCountSchedule,
			func() (river.JobArgs, *river.InsertOpts) {
				return worker_types.QueueCountJobArgs{}, &river.InsertOpts{Priority: 2}
			},
			&river.PeriodicJobOpts{},
		),
	}

	riverClient, err := river.NewClient(riverpgxv5.New(pool), &river.Config{
		Queues: map[string]river.QueueConfig{
			river.QueueDefault: {MaxWorkers: numWorkers},
		},
		JobTimeout:      10 * time.Minute,
		Logger:          logger,
		MaxAttempts:     8, // This is roughly an hour of retries
		Workers:         workers,
		PeriodicJobs:    periodicJobs,
		SoftStopTimeout: 29 * time.Second, // Client stops fetching new jobs and waits for in-progress jobs to complete before canceling them; ECS cancels after 30s
	})

	if err != nil {
		logger.Error("failed to init river client", "error", err)
		panic(err)
	}

	return riverClient
}

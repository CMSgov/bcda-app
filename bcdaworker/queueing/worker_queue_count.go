package queueing

import (
	"context"
	"database/sql"
	"fmt"
	"os"

	bcdaaws "github.com/CMSgov/bcda-app/bcda/aws"
	"github.com/CMSgov/bcda-app/bcda/constants"
	"github.com/CMSgov/bcda-app/bcdaworker/queueing/worker_types"
	"github.com/CMSgov/bcda-app/log"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/riverqueue/river"
	"github.com/sirupsen/logrus"
)

type QueueCountJobWorker struct {
	river.WorkerDefaults[worker_types.QueueCountJobArgs]
	db *sql.DB
}

func (w *QueueCountJobWorker) Work(ctx context.Context, rjob *river.Job[worker_types.QueueCountJobArgs]) error {
	ctx = log.NewStructuredLoggerEntry(log.Worker, ctx)
	ctx, logger := log.SetLoggerFields(ctx, logrus.Fields{
		"job_type": "queue_count",
		"job_id":   rjob.ID,
	})
	logger.Info("running QueueCount Job")

	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(constants.DefaultRegion))
	if err != nil {
		logger.Errorf("error configuring client: %+v", err)
		return err
	}
	client := cloudwatch.NewFromConfig(cfg)

	queueCount, err := getJobQueueCount(w.db)
	if err != nil {
		logger.Errorf("failed to get job queue count: %+v", err)
		return err
	}

	err = updateJobQueueCount(ctx, client, queueCount)
	if err != nil {
		logger.Errorf("failed to update job queue count metric: %+v", err)
		return err
	}

	return nil
}

func getJobQueueCount(db *sql.DB) (float64, error) {
	row := db.QueryRow(`SELECT COUNT(*) FROM river_job WHERE kind = 'ProcessJob' AND state NOT IN ('completed', 'cancelled', 'discarded');`)

	var count int
	if err := row.Scan(&count); err != nil {
		return 0, err
	}

	return float64(count), nil
}

func updateJobQueueCount(ctx context.Context, client bcdaaws.CustomCloudwatchClient, queueCount float64) error {
	cloudWatchEnv := os.Getenv("DEPLOYMENT_TARGET")

	if cloudWatchEnv == "" {
		return fmt.Errorf("no deployment target (env) set")
	}

	err := bcdaaws.PutMetricSample(
		ctx,
		client,
		"BCDA",
		"JobQueueCount",
		"Count",
		queueCount,
		[]types.Dimension{{Name: aws.String("Environment"), Value: aws.String(cloudWatchEnv)}},
	)
	if err != nil {
		return err
	}

	return nil
}

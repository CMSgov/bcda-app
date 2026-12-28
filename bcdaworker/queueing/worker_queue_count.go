package queueing

import (
	"context"
	"database/sql"
	"fmt"

	bcdaaws "github.com/CMSgov/bcda-app/bcda/aws"
	"github.com/CMSgov/bcda-app/bcda/constants"
	"github.com/CMSgov/bcda-app/bcdaworker/queueing/worker_types"
	"github.com/CMSgov/bcda-app/conf"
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
		return fmt.Errorf("error configuring cloudwatch client: %+w", err)
	}
	client := cloudwatch.NewFromConfig(cfg)

	err = updateJobQueueCountCloudwatchMetric(ctx, w.db, client)
	if err != nil {
		logger.Errorf("Failed to update job queue count Cloudwatch metric, err: %v", err)
	}

	return nil
}

func updateJobQueueCountCloudwatchMetric(ctx context.Context, db *sql.DB, client bcdaaws.CustomCloudwatchClient) error {
	cloudWatchEnv := conf.GetEnv("DEPLOYMENT_TARGET")

	if cloudWatchEnv != "" {
		queueCount, err := getJobQueueCount(db)
		if err != nil {
			return err
		}

		err = bcdaaws.PutMetricSample(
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
	}

	return nil
}

func getJobQueueCount(db *sql.DB) (float64, error) {
	row := db.QueryRow(`SELECT COUNT(*) FROM river_job WHERE state NOT IN ('completed', 'cancelled', 'discarded');`)

	var count int
	if err := row.Scan(&count); err != nil {
		return 0, err
	}

	return float64(count), nil
}

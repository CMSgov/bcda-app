package queueing

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/CMSgov/bcda-app/bcda/constants"
	"github.com/CMSgov/bcda-app/bcda/models"
	"github.com/CMSgov/bcda-app/bcda/service"
	"github.com/CMSgov/bcda-app/bcda/utils"
	"github.com/CMSgov/bcda-app/bcdaworker/queueing/worker_types"
	"github.com/CMSgov/bcda-app/bcdaworker/repository"
	"github.com/CMSgov/bcda-app/bcdaworker/repository/postgres"
	"github.com/CMSgov/bcda-app/bcdaworker/worker"
	"github.com/CMSgov/bcda-app/log"
	"github.com/ccoveille/go-safecast"
	"github.com/riverqueue/river"
	"github.com/sirupsen/logrus"
)

type JobWorker struct {
	river.WorkerDefaults[worker_types.JobEnqueueArgs]
	db  *sql.DB
	cfg service.Config
}

// previously this was set to -1 which translates to no timeout, 30m seems like plenty of time
// to handle a subjob, but could do with some future adjustment if needed
func (w *JobWorker) Timeout(*river.Job[worker_types.JobEnqueueArgs]) time.Duration {
	minutes := utils.GetEnvInt("PROCESS_JOB_TIMEOUT_MINUTES", 30)
	return time.Duration(minutes) * time.Minute
}

func (w *JobWorker) Work(ctx context.Context, rjob *river.Job[worker_types.JobEnqueueArgs]) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			jobID, err := safecast.ToInt64(rjob.Args.ID)
			if err != nil {
				return err
			}

			ctx = log.NewStructuredLoggerEntry(log.Worker, ctx)
			ctx, logger := log.SetLoggerFields(ctx, logrus.Fields{
				"transaction_id": rjob.Args.TransactionID,
				"job_id":         jobID,
				"subjob_id":      rjob.ID,
			})

			if rjob.Attempt > (constants.WorkerMaxRetries - 3) {
				logger.Warnf("subjob has been attempted more than %d times. Attempt: %d", (constants.WorkerMaxRetries - 3), rjob.Attempt)
			}

			// TODO: use pgxv5 when available
			mainDB := w.db
			workerInstance := worker.NewWorker(mainDB, w.cfg)
			repo := postgres.NewRepository(mainDB)

			defer updateJobQueueCountCloudwatchMetric(ctx, mainDB, logger)

			exportJob, err, ackJob := validateJob(ctx, w.cfg, ValidateJobConfig{
				WorkerInstance: workerInstance,
				Logger:         logger,
				Repository:     repo,
				JobID:          jobID,
				QJobID:         rjob.ID,
				Args:           rjob.Args,
				ErrorCount:     len(rjob.Errors),
			})
			if ackJob {
				// End logic here, basically acknowledge and return which will remove it from the queue.
				return nil
			}
			// Return error when we want to mark a job as having errored out, which will mark it to be retried
			if err != nil {
				if rjob.Attempt == constants.WorkerMaxRetries {
					logger.Error("subjob has hit maximum retries and has errored out on validation, err: %v", err)

					err := handleSubjobFailure(ctx, repo, logger, rjob)
					if err != nil {
						logger.Error("failed to handle subjob failure, err: %v", err)
					}

					return nil
				}

				return err
			}

			// start a goroutine that will periodically check the status of the parent job
			go checkIfCancelled(ctx, repo, cancel, jobID, 15)

			if err := workerInstance.ProcessJob(ctx, rjob.ID, *exportJob, rjob.Args); err != nil {
				logger.Error("failed to process job, err: %v", err)

				if rjob.Attempt == constants.WorkerMaxRetries {
					logger.Error("subjob has hit maximum retries and has errored out on processing, err: %v", err)

					err := handleSubjobFailure(ctx, repo, logger, rjob)
					if err != nil {
						logger.Error("failed to handle subjob failure, err: %v", err)
					}

					return nil
				}

				return err
			}

			return nil
		}
	}
}

func handleSubjobFailure(ctx context.Context, repo repository.Repository, logger logrus.FieldLogger, subjob *river.Job[worker_types.JobEnqueueArgs]) error {
	logger.Error("subjob errors: %v", subjob.Errors)

	jobID, err := safecast.ToUint(subjob.Args.ID)
	if err != nil {
		return err
	}

	// see if a blank key already exists for this subjob, if so we dont want to create a failure one
	// each subjob should have one max "finalized" job_key (ie a blank, failure, or successfull file)
	// and can additionally have a an -errors file as well
	foundJobKey, err := repo.GetJobKey(ctx, jobID, subjob.ID)
	if errors.Is(err, repository.ErrJobKeyNotFound) { // no job_key exists, create one
		jobKey := models.JobKey{
			JobID:        jobID,
			QueJobID:     &subjob.ID,
			FileName:     constants.SubJobFailureFileName,
			ResourceType: subjob.Args.ResourceType,
		}
		createErr := repo.CreateJobKey(ctx, jobKey)
		if createErr != nil {
			return createErr
		}
	} else if err != nil { // unexpected err
		return err
	} else if foundJobKey != nil && foundJobKey.FileName == models.BlankFileName { // update foundJobKey to indicate failure
		foundJobKey.FileName = constants.SubJobFailureFileName
		updateErr := repo.UpdateJobKey(ctx, *foundJobKey)
		if updateErr != nil {
			return updateErr
		}
	}

	return nil
}

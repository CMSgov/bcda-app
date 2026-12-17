package queueing

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/CMSgov/bcda-app/bcda/service"
	"github.com/CMSgov/bcda-app/bcda/utils"
	"github.com/CMSgov/bcda-app/bcdaworker/queueing/worker_types"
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
	// EOB FLOW Step 1 (Subjob Execution, Timeout & Retry Guardrails):
	// River executes each subjob here with JobWorker.Timeout() (PROCESS_JOB_TIMEOUT_MINUTES,
	// default 30m, overriding river.Config.JobTimeout of 10m) and MaxAttempts: 8 (river.go).
	//
	// NEEDS IMPROVEMENT (Ticket 9905 - Discarded subjobs strand parent jobs):
	// If all 8 attempts fail (e.g. Exit code 137 OOM kills rescued after ~1h, or persistent BFD
	// errors), River marks the subjob "discarded" without creating a job_key. CheckJobCompleteAndCleanup
	// waits on completedCount >= j.JobCount, and CleanupJobWorker only sweeps Archived/Failed/Cancelled
	// jobs, leaving the parent job stuck "In Progress" indefinitely.
	// HOW TO FIX: On the final attempt (rjob.Attempt >= rjob.MaxAttempts) or via a River ErrorHandler,
	// mark the parent job Failed so it stops stalling and gets cleaned up.
	//
	// NEEDS IMPROVEMENT (Container runtime guardrail):
	// GOMEMLIMIT is not configured in ECS (ops/services/23-worker/main.tf), so Go's GC is unaware
	// of the cgroup ceiling under concurrent WORKER_POOL_SIZE bursts. Set GOMEMLIMIT to ~80-85% of
	// container memory alongside streaming fixes.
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

			if rjob.Attempt > 5 {
				logger.Warnf("subjob has been attempted more than 5 times. Attempt: %d", rjob.Attempt)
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
				return err
			}

			// start a goroutine that will periodically check the status of the parent job
			go checkIfCancelled(ctx, repo, cancel, jobID, 15)

			if err := workerInstance.ProcessJob(ctx, rjob.ID, *exportJob, rjob.Args); err != nil {
				err := fmt.Errorf("failed to process job, err: %w", err)
				logger.Error(err)
				return err
			}

			return nil
		}
	}
}

package queueing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/CMSgov/bcda-app/bcda/client"
	"github.com/CMSgov/bcda-app/bcda/constants"
	"github.com/CMSgov/bcda-app/bcda/database"
	"github.com/CMSgov/bcda-app/bcda/models"
	"github.com/CMSgov/bcda-app/bcda/models/postgres"
	"github.com/CMSgov/bcda-app/bcda/models/postgres/postgrestest"
	"github.com/CMSgov/bcda-app/bcda/service"
	"github.com/CMSgov/bcda-app/bcda/testUtils"
	"github.com/CMSgov/bcda-app/bcdaworker/queueing/worker_types"
	"github.com/CMSgov/bcda-app/bcdaworker/repository"
	"github.com/CMSgov/bcda-app/conf"
	"github.com/CMSgov/bcda-app/db"
	"github.com/CMSgov/bcda-app/log"
	"github.com/ccoveille/go-safecast"
	"github.com/pborman/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"github.com/testcontainers/testcontainers-go"
)

// TestWork acts as an end-to-end verification of the entire process:
// adding a job, picking up the job, processing the job, and closing the client
func TestWork_Integration(t *testing.T) {
	logger := logrus.New()
	// Set up the logger since we're using the real client
	client.SetLogger(logger)

	env := conf.GetEnv("DEPLOYMENT_TARGET")
	conf.SetEnv(t, "DEPLOYMENT_TARGET", uuid.New())
	t.Cleanup(func() { conf.SetEnv(t, "DEPLOYMENT_TARGET", env) })

	defer func(payload, staging string) {
		conf.SetEnv(t, "FHIR_PAYLOAD_DIR", payload)
		conf.SetEnv(t, "FHIR_STAGING_DIR", staging)
	}(conf.GetEnv("FHIR_PAYLOAD_DIR"), conf.GetEnv("FHIR_STAGING_DIR"))

	defer func(cert, key, ca string) {
		conf.SetEnv(t, "BB_CLIENT_CERT_FILE", cert)
		conf.SetEnv(t, "BB_CLIENT_KEY_FILE", key)
		conf.SetEnv(t, "BB_CLIENT_CA_FILE", ca)
	}(conf.GetEnv("BB_CLIENT_CERT_FILE"), conf.GetEnv("BB_CLIENT_KEY_FILE"), conf.GetEnv("BB_CLIENT_CA_FILE"))

	conf.SetEnv(t, "BB_CLIENT_CERT_FILE", "../../shared_files/decrypted/bfd-dev-test-cert.pem")
	conf.SetEnv(t, "BB_CLIENT_KEY_FILE", "../../shared_files/decrypted/bfd-dev-test-key.pem")
	conf.SetEnv(t, "BB_CLIENT_CA_FILE", "../../shared_files/localhost.crt")

	// Ensure we do not clutter our working directory with any data
	tempDir1, err := os.MkdirTemp("", "*")
	if err != nil {
		t.Fatal(err.Error())
	}
	tempDir2, err := os.MkdirTemp("", "*")
	if err != nil {
		t.Fatal(err.Error())
	}
	conf.SetEnv(t, "FHIR_PAYLOAD_DIR", tempDir1)
	conf.SetEnv(t, "FHIR_STAGING_DIR", tempDir2)

	db := database.Connect()
	defer db.Close()
	pool := database.ConnectPool()
	defer pool.Close()

	cmsID := testUtils.RandomHexID()[0:4]
	aco := models.ACO{UUID: uuid.NewRandom(), CMSID: &cmsID}
	postgrestest.CreateACO(t, db, aco)
	job := models.Job{ACOID: aco.UUID, Status: models.JobStatusPending}
	postgrestest.CreateJobs(t, db, &job)

	defer postgrestest.DeleteACO(t, db, aco.UUID)

	ctx := t.Context()

	driver := riverpgxv5.New(pool)
	err = driver.GetExecutor().Exec(ctx, `delete from river_job`)
	assert.Nil(t, err)
	t.Cleanup(func() {
		_ = driver.GetExecutor().Exec(context.Background(), `delete from river_job`)
	})

	riverLogger := log.NewSlogLogger("worker")
	cfg, err := service.LoadConfig()
	require.NoError(t, err)
	riverClient := CreateRiverClient(riverLogger, db, 1, *cfg)

	err = riverClient.Start(ctx)
	assert.Nil(t, err)
	defer func() {
		err := riverClient.Stop(ctx)
		assert.Nil(t, err)
	}()

	id, _ := safecast.ToInt(job.ID)
	jobArgs := worker_types.JobEnqueueArgs{ID: id, ACOID: cmsID, BBBasePath: uuid.New(), ResourceType: "Patient"}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err.Error())
	}
	defer func() {
		if err != nil {
			if err1 := tx.Rollback(ctx); err1 != nil {
				t.Logf("Failed to rollback pgx transaction: %s", err1.Error())
			}
		}
	}()

	enqueuer := NewEnqueuer(db, pool, *cfg)
	err = enqueuer.AddJob(ctx, tx, jobArgs, 1)
	assert.NoError(t, err)

	err = tx.Commit(ctx)
	if err != nil {
		t.Fatal(err.Error())
	}

	timeout := time.After(10 * time.Second)
	for {
		select {
		case <-timeout:
			t.Fatal("Job not completed in alloted time.")
			return
		default:
			currentJob := postgrestest.GetJobByID(t, db, job.ID)
			// don't wait for a job if it has a terminal status
			if isTerminalStatus(currentJob.Status) {
				return
			}
			logger.Infof("Waiting on job to be completed. Current status %s.", currentJob.Status)
			time.Sleep(100 * time.Millisecond)
		}
	}
}

func isTerminalStatus(status models.JobStatus) bool {
	switch status {
	case models.JobStatusCompleted,
		models.JobStatusCancelled,
		models.JobStatusFailed:
		return true
	}
	return false
}

type ProcessJobTestSuite struct {
	suite.Suite
	db          *sql.DB
	cfg         *service.Config
	dbContainer db.TestDatabaseContainer
}

func TestProcessJobTestSuite(t *testing.T) {
	suite.Run(t, new(ProcessJobTestSuite))
}

func (s *ProcessJobTestSuite) SetupSuite() {
	var err error
	s.dbContainer, err = db.NewTestDatabaseContainer()
	require.NoError(s.T(), err)
}

func (s *ProcessJobTestSuite) SetupTest() {
	var err error
	err = s.dbContainer.ExecuteDir("testdata/")
	require.NoError(s.T(), err)
	s.db, err = s.dbContainer.NewSqlDbConnection()
	require.NoError(s.T(), err)
	acoCfg := &service.Config{
		RunoutConfig: service.RunoutConfig{
			CutoffDurationDays: 180,
			ClaimThruDate:      "2020-12-31",
		},
		ACOConfigs: []service.ACOConfig{
			{Pattern: "A.*", SharedExport: false},
		},
	}
	err = acoCfg.ComputeFields()
	require.NoError(s.T(), err)
	s.cfg = acoCfg
}

func (s *ProcessJobTestSuite) TearDownTest() {
	var err error
	err = s.db.Close()
	require.NoError(s.T(), err)
	err = s.dbContainer.RestoreSnapshot("Base")
	require.NoError(s.T(), err)
}

func (s *ProcessJobTestSuite) TearDownSuite() {
	defer func() {
		if err := testcontainers.TerminateContainer(s.dbContainer.Container); err != nil {
			s.T().Log(fmt.Errorf("failed to terminate container: %w", err))
		}
	}()
}

func (s *ProcessJobTestSuite) TestWork_MaxAttempts_FailsOnValidation() {
	worker := JobWorker{
		db:  s.db,
		cfg: *s.cfg,
	}
	job := river.Job[worker_types.JobEnqueueArgs]{
		JobRow: &rivertype.JobRow{
			Attempt: constants.WorkerMaxRetries,
		},
		Args: worker_types.JobEnqueueArgs{
			BBBasePath: constants.BFDV3Path,
			ID:         1001, // this job wont exist in the db, thus failing validation
		},
	}

	err := worker.Work(s.T().Context(), &job)
	require.NoError(s.T(), err)

	repo := postgres.NewRepository(s.db)
	failureJobkey, err := repo.GetJobKey(s.T().Context(), 1001, constants.SubJobFailureFileName)
	require.NoError(s.T(), err)
	require.NotEmpty(s.T(), failureJobkey)
}

func (s *ProcessJobTestSuite) TestWork_MaxAttempts_FailsOnProcessing() {
	s.T().Setenv("EXPORT_FAIL_PCT", "bad int string")

	repo := postgres.NewRepository(s.db)
	job := models.Job{
		ACOID:  uuid.Parse("ba21d24d-cd96-4d7d-a691-b0e8c88e67a5"), // matches testdata ACO
		Status: models.JobStatusPending,
	}

	jobID, err := repo.CreateJob(s.T().Context(), job)
	require.NoError(s.T(), err)

	worker := JobWorker{
		db:  s.db,
		cfg: *s.cfg,
	}
	rjob := river.Job[worker_types.JobEnqueueArgs]{
		JobRow: &rivertype.JobRow{
			Attempt: constants.WorkerMaxRetries,
		},
		Args: worker_types.JobEnqueueArgs{
			BBBasePath: constants.BFDV3Path,
			ID:         int(jobID),
		},
	}

	err = worker.Work(s.T().Context(), &rjob)
	require.NoError(s.T(), err)

	failureJobkey, err := repo.GetJobKey(s.T().Context(), jobID, constants.SubJobFailureFileName)
	require.NoError(s.T(), err)
	require.NotEmpty(s.T(), failureJobkey)
}

func (s *ProcessJobTestSuite) TestHandleSubjobFailure() {
	// happy path is covered in above TestWork tests

	subjob := &river.Job[worker_types.JobEnqueueArgs]{
		JobRow: &rivertype.JobRow{
			ID:      100,
			Attempt: constants.WorkerMaxRetries,
		},
		Args: worker_types.JobEnqueueArgs{
			ID:           1,
			ResourceType: "test-resource",
		},
	}
	parentJobID := uint(subjob.Args.ID)
	subjobID := int64(subjob.ID)

	s.T().Run("Unexpected DB error", func(t *testing.T) {
		repo := &repository.MockWorkerRepository{}
		repo.On("GetJobKey", mock.Anything, parentJobID, subjobID).Return(nil, errors.New("unexpected DB error"))

		err := handleSubjobFailure(context.Background(), repo, logrus.New(), subjob)
		assert.Error(t, err)
	})

	s.T().Run("no JobKey found", func(t *testing.T) {
		repo := &repository.MockWorkerRepository{}
		repo.On("GetJobKey", mock.Anything, parentJobID, subjobID).Return(nil, repository.ErrJobKeyNotFound)
		repo.On("CreateJobKey", mock.Anything, models.JobKey{
			JobID:        1,
			QueJobID:     &subjobID,
			FileName:     constants.SubJobFailureFileName,
			ResourceType: subjob.Args.ResourceType,
		}).Return(nil)

		err := handleSubjobFailure(context.Background(), repo, logrus.New(), subjob)
		assert.NoError(t, err)
	})

	s.T().Run("no JobKey found, error on CreateJobKey returns err", func(t *testing.T) {
		repo := &repository.MockWorkerRepository{}
		repo.On("GetJobKey", mock.Anything, parentJobID, subjobID).Return(nil, repository.ErrJobKeyNotFound)
		repo.On("CreateJobKey", mock.Anything, mock.Anything).Return(errors.New("create failed"))

		err := handleSubjobFailure(context.Background(), repo, logrus.New(), subjob)
		assert.Error(t, err)
	})

	s.T().Run("JobKey with blank file name found, updates existing", func(t *testing.T) {
		existingJobKey := &models.JobKey{
			JobID:        1,
			QueJobID:     &subjobID,
			FileName:     models.BlankFileName,
			ResourceType: subjob.Args.ResourceType,
		}

		repo := &repository.MockWorkerRepository{}
		repo.On("GetJobKey", mock.Anything, parentJobID, subjobID).Return(existingJobKey, nil)
		existingJobKey.FileName = constants.SubJobFailureFileName
		repo.On("UpdateJobKey", mock.Anything, existingJobKey).Return(nil)

		err := handleSubjobFailure(context.Background(), repo, logrus.New(), subjob)
		assert.NoError(t, err)
	})

	s.T().Run("JobKey with blank file name found, error on UpdateJobKey returns err", func(t *testing.T) {
		existingJobKey := &models.JobKey{
			JobID:        1,
			QueJobID:     &subjobID,
			FileName:     models.BlankFileName,
			ResourceType: subjob.Args.ResourceType,
		}

		repo := &repository.MockWorkerRepository{}
		repo.On("GetJobKey", mock.Anything, parentJobID, subjobID).Return(existingJobKey, nil)
		repo.On("UpdateJobKey", mock.Anything, mock.Anything).Return(errors.New("update failed"))

		err := handleSubjobFailure(context.Background(), repo, logrus.New(), subjob)
		assert.Error(t, err)
	})

	s.T().Run("JobKey with successfull filename found, do nothing", func(t *testing.T) {
		existingJobKey := &models.JobKey{
			JobID:        1,
			QueJobID:     &subjobID,
			FileName:     fmt.Sprintf("%s.ndjson", uuid.NewRandom().String()),
			ResourceType: subjob.Args.ResourceType,
		}

		repo := &repository.MockWorkerRepository{}
		repo.On("GetJobKey", mock.Anything, parentJobID, subjobID).Return(existingJobKey, nil)

		err := handleSubjobFailure(context.Background(), repo, logrus.New(), subjob)
		assert.NoError(t, err)
	})
}

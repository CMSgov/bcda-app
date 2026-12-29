package queueing

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/CMSgov/bcda-app/bcda/api/request_types"
	"github.com/CMSgov/bcda-app/bcda/models"
	"github.com/CMSgov/bcda-app/bcda/models/postgres"
	"github.com/CMSgov/bcda-app/bcda/web/middleware"
	"github.com/CMSgov/bcda-app/bcdaworker/queueing/worker_types"
	"github.com/CMSgov/bcda-app/db"
	"github.com/CMSgov/bcda-app/log"
	authMw "github.com/CMSgov/bcda-app/middleware"
	pgxv5Pool "github.com/jackc/pgx/v5/pgxpool"
	"github.com/pborman/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertest"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"github.com/testcontainers/testcontainers-go"
)

type QueueCountWorkerTestSuite struct {
	suite.Suite
	r           models.Repository
	db          *sql.DB
	pool        *pgxv5Pool.Pool
	ctx         context.Context
	dbContainer db.TestDatabaseContainer
}

func TestQueueCountWorkerTestSuite(t *testing.T) {
	suite.Run(t, new(QueueCountWorkerTestSuite))
}

func (s *QueueCountWorkerTestSuite) SetupSuite() {
	var err error
	s.dbContainer, err = db.NewTestDatabaseContainer()
	require.NoError(s.T(), err)
}

func (s *QueueCountWorkerTestSuite) TearDownSuite() {
	defer func() {
		if err := testcontainers.TerminateContainer(s.dbContainer.Container); err != nil {
			s.T().Log(fmt.Errorf("failed to terminate container: %w", err))
		}
	}()
}

func (s *QueueCountWorkerTestSuite) SetupTest() {
	var err error
	err = s.dbContainer.ExecuteDir("testdata/")
	require.NoError(s.T(), err)
	s.db, err = s.dbContainer.NewSqlDbConnection()
	require.NoError(s.T(), err)
	s.pool, err = s.dbContainer.NewPgxPoolConnection()
	require.NoError(s.T(), err)
	s.r = postgres.NewRepository(s.db)
	require.NoError(s.T(), err)

	var lggr logrus.Logger
	newLogEntry := &log.StructuredLoggerEntry{Logger: lggr.WithFields(logrus.Fields{"cms_id": "A9999", "transaction_id": uuid.NewRandom().String()})}
	ctx := context.WithValue(context.Background(), log.CtxLoggerKey, newLogEntry)
	ctx = middleware.SetRequestParamsCtx(ctx, request_types.RequestParameters{})
	s.ctx = context.WithValue(ctx, authMw.CtxTransactionKey, uuid.New())
}

func (s *QueueCountWorkerTestSuite) TearDownTest() {
	var err error
	err = s.db.Close()
	require.NoError(s.T(), err)
	err = s.dbContainer.RestoreSnapshot("Base")
	require.NoError(s.T(), err)
}

func (s *QueueCountWorkerTestSuite) TestWork_Integration() {
	jobArgs := &river.Job[worker_types.QueueCountJobArgs]{
		Args: worker_types.QueueCountJobArgs{},
	}

	worker := &QueueCountJobWorker{db: s.db}
	driver := riverpgxv5.New(s.pool)
	err := driver.GetExecutor().Exec(context.Background(), `delete from river_job`)
	if err != nil {
		s.T().Log(err)
	}
	w := rivertest.NewWorker(s.T(), driver, &river.Config{}, worker)
	d := s.pool
	tx, err := d.Begin(s.ctx)
	if err != nil {
		s.T().Log(err)
	}

	result, err := w.Work(s.ctx, s.T(), tx, jobArgs.Args, &river.InsertOpts{})
	assert.NoError(s.T(), err)
	assert.Equal(s.T(), river.EventKindJobCompleted, result.EventKind)
}

func (s *QueueCountWorkerTestSuite) TestGetJobQueueCount() {
	s.T().Run("no subjobs, should return 0", func(t *testing.T) {
		count, err := getJobQueueCount(s.db)

		assert.NoError(t, err)
		assert.Equal(t, float64(0), count)
	})

	s.T().Run("with subjobs, should return appropriate count", func(t *testing.T) {
		// to be worked on states, should count towards total
		_, err := s.db.Exec(`INSERT INTO river_job (kind, state, max_attempts, args) VALUES ('ProcessJob', 'pending', 1, '{}')`)
		assert.NoError(t, err)
		_, err = s.db.Exec(`INSERT INTO river_job (kind, state, max_attempts, args) VALUES ('ProcessJob', 'scheduled', 1, '{}')`)
		assert.NoError(t, err)
		_, err = s.db.Exec(`INSERT INTO river_job (kind, state, max_attempts, args) VALUES ('ProcessJob', 'available', 1, '{}')`)
		assert.NoError(t, err)
		_, err = s.db.Exec(`INSERT INTO river_job (kind, state, max_attempts, args) VALUES ('ProcessJob', 'running', 1, '{}')`)
		assert.NoError(t, err)
		_, err = s.db.Exec(`INSERT INTO river_job (kind, state, max_attempts, args) VALUES ('ProcessJob', 'retryable', 1, '{}')`)
		assert.NoError(t, err)

		// terminal states, should not count towards total
		_, err = s.db.Exec(`INSERT INTO river_job (kind, state, max_attempts, args, finalized_at) VALUES ('ProcessJob', 'completed', 1, '{}', NOW())`)
		assert.NoError(t, err)
		_, err = s.db.Exec(`INSERT INTO river_job (kind, state, max_attempts, args, finalized_at) VALUES ('ProcessJob', 'cancelled', 1, '{}', NOW())`)
		assert.NoError(t, err)
		_, err = s.db.Exec(`INSERT INTO river_job (kind, state, max_attempts, args, finalized_at) VALUES ('ProcessJob', 'discarded', 1, '{}', NOW())`)
		assert.NoError(t, err)

		// different kind of job, should not count
		_, err = s.db.Exec(`INSERT INTO river_job (kind, state, max_attempts, args) VALUES ('TestJob', 'pending', 1, '{}')`)
		assert.NoError(t, err)

		count, err := getJobQueueCount(s.db)

		assert.NoError(t, err)
		assert.Equal(t, float64(5), count)
	})
}

func (s *QueueCountWorkerTestSuite) TestUpdateJobQueueCount() {
	s.T().Run("happy path", func(t *testing.T) {
		s.T().Setenv("DEPLOYMENT_TARGET", "testing")

		err := updateJobQueueCount(t.Context(), 5)

		assert.NoError(t, err)
	})

	s.T().Run("no deployment target (env) set", func(t *testing.T) {
		s.T().Setenv("DEPLOYMENT_TARGET", "")

		err := updateJobQueueCount(t.Context(), 5)

		assert.Error(t, err)
	})
}

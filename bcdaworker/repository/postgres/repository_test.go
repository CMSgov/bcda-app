package postgres_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/CMSgov/bcda-app/bcda/constants"
	"github.com/CMSgov/bcda-app/bcda/models"
	bcdaPostgres "github.com/CMSgov/bcda-app/bcda/models/postgres"
	"github.com/CMSgov/bcda-app/bcda/models/postgres/postgrestest"
	"github.com/CMSgov/bcda-app/bcda/testUtils"
	"github.com/CMSgov/bcda-app/bcdaworker/repository"
	"github.com/CMSgov/bcda-app/bcdaworker/repository/postgres"
	"github.com/CMSgov/bcda-app/db"
	"github.com/ccoveille/go-safecast"
	"github.com/pborman/uuid"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"github.com/testcontainers/testcontainers-go"
)

type RepositoryTestSuite struct {
	suite.Suite

	db          *sql.DB
	repository  *postgres.Repository
	dbContainer db.TestDatabaseContainer
}

func TestRepositoryTestSuite(t *testing.T) {
	suite.Run(t, new(RepositoryTestSuite))
}

func (r *RepositoryTestSuite) SetupSuite() {
	var err error
	r.dbContainer, err = db.NewTestDatabaseContainer()
	require.NoError(r.T(), err)
}

func (s *RepositoryTestSuite) TearDownSuite() {
	defer func() {
		if err := testcontainers.TerminateContainer(s.dbContainer.Container); err != nil {
			s.T().Log(fmt.Errorf("failed to terminate container: %w", err))
		}
	}()
}

func (r *RepositoryTestSuite) SetupTest() {
	var err error
	r.db, err = r.dbContainer.NewSqlDbConnection()
	require.NoError(r.T(), err)
	r.repository = postgres.NewRepository(r.db)
}

func (r *RepositoryTestSuite) TearDownTest() {
	r.db.Close()
	err := r.dbContainer.RestoreSnapshot("Base")
	require.NoError(r.T(), err)
}

// TestACOMethods validates the CRUD operations associated with the acos table
func (r *RepositoryTestSuite) TestACOMethods() {
	assert := r.Assert()
	ctx := context.Background()

	cmsID := testUtils.RandomHexID()[0:4]
	aco := models.ACO{UUID: uuid.NewRandom(), Name: uuid.New(), CMSID: &cmsID}
	postgrestest.CreateACO(r.T(), r.db, aco)
	defer postgrestest.DeleteACO(r.T(), r.db, aco.UUID)

	aco1, err := r.repository.GetACOByUUID(ctx, aco.UUID)
	assert.NoError(err)
	assert.Equal(cmsID, *aco1.CMSID)
	assert.Equal(aco.Name, aco1.Name)

	other := uuid.NewRandom()
	_, err = r.repository.GetACOByUUID(ctx, other)
	assert.EqualError(err, "no ACO record found for uuid "+other.String())
}

// TestCCLFBeneficiariesMethods validates the CRUD operations associated with the cclf_beneficiaries table
func (r *RepositoryTestSuite) TestCCLFBeneficiariesMethods() {
	assert := r.Assert()
	ctx := context.Background()

	// Since we have a foreign key tie, we need the cclf file to exist before creating associated benes
	cclfFile := &models.CCLFFile{CCLFNum: 8, ACOCMSID: testUtils.RandomHexID()[0:4], Timestamp: time.Now(), PerformanceYear: 19, Name: uuid.New()}
	postgrestest.CreateCCLFFile(r.T(), r.db, cclfFile)
	defer postgrestest.DeleteCCLFFilesByCMSID(r.T(), r.db, cclfFile.ACOCMSID)

	bene := models.CCLFBeneficiary{FileID: cclfFile.ID, MBI: testUtils.RandomMBI(r.T()), BlueButtonID: testUtils.RandomHexID()}
	postgrestest.CreateCCLFBeneficiary(r.T(), r.db, &bene)

	bene1, err := r.repository.GetCCLFBeneficiaryByID(ctx, bene.ID)
	assert.NoError(err)
	assert.Equal(bene, *bene1)

	newBlueButtonID := testUtils.RandomHexID()
	err = r.repository.UpdateCCLFBeneficiaryBlueButtonID(ctx, bene.ID, newBlueButtonID)
	assert.NoError(err)

	bene2, err := r.repository.GetCCLFBeneficiaryByID(ctx, bene.ID)
	assert.NoError(err)
	assert.Equal(newBlueButtonID, bene2.BlueButtonID)

	id, err := safecast.ToUint(testUtils.CryptoRandInt31())
	if err != nil {
		panic(err)
	}
	_, err = r.repository.GetCCLFBeneficiaryByID(ctx, id)
	assert.EqualError(err, "sql: no rows in result set")
}

// TestJobsMethods validates the CRUD operations associated with the jobs table
func (r *RepositoryTestSuite) TestJobsMethods() {
	var err error
	// Account for time precision in postgres
	now := time.Now().Round(time.Millisecond).UTC()

	assert := r.Assert()
	ctx := context.Background()

	cmsID := testUtils.RandomHexID()[0:4]
	// Since jobs have a foreign key tie to the ACO, we need to ensure the ACO exists
	// before creating the job
	aco := models.ACO{UUID: uuid.NewRandom(), Name: uuid.New(), CMSID: &cmsID}
	postgrestest.CreateACO(r.T(), r.db, aco)
	defer postgrestest.DeleteACO(r.T(), r.db, aco.UUID)

	failed := models.Job{ACOID: aco.UUID, Status: models.JobStatusFailed, TransactionTime: now, BenesAttributedToACO: 5}
	completed := models.Job{ACOID: aco.UUID, Status: models.JobStatusCompleted, TransactionTime: now, BenesAttributedToACO: 10}
	// postgrestest.CreateJobs(r.T(), r.db, &failed, &completed)

	bcdaRepo := bcdaPostgres.NewRepository(r.db)
	failed.ID, err = bcdaRepo.CreateJob(ctx, failed)
	assert.NoError(err)
	completed.ID, err = bcdaRepo.CreateJob(ctx, completed)
	assert.NoError(err)

	failedRetr, err := r.repository.GetJobByID(ctx, failed.ID)
	assert.NoError(err)
	assert.Equal(failed.ACOID, failedRetr.ACOID)
	assert.Equal(failed.Status, failedRetr.Status)
	assert.Equal(failed.TransactionTime, failedRetr.TransactionTime)
	assert.Equal(failed.BenesAttributedToACO, failedRetr.BenesAttributedToACO)

	failed.Status = models.JobStatusArchived
	assert.NoError(r.repository.UpdateJobStatus(ctx, failed.ID, failed.Status))
	afterUpdate, err := r.repository.GetJobByID(ctx, failed.ID)
	assert.NoError(err)

	assert.True(afterUpdate.UpdatedAt.After(failed.UpdatedAt))
	assert.Equal(failed.ACOID, afterUpdate.ACOID)
	assert.Equal(failed.Status, afterUpdate.Status)
	assert.Equal(failed.TransactionTime, afterUpdate.TransactionTime)
	assert.Equal(failed.BenesAttributedToACO, afterUpdate.BenesAttributedToACO)

	failed.Status = models.JobStatusExpired
	assert.NoError(r.repository.UpdateJobStatusCheckStatus(ctx, failed.ID, models.JobStatusArchived, failed.Status))
	afterUpdate, err = r.repository.GetJobByID(ctx, failed.ID)
	assert.NoError(err)
	assert.True(afterUpdate.UpdatedAt.After(failed.UpdatedAt))
	assert.Equal(failed.ACOID, afterUpdate.ACOID)
	assert.Equal(failed.Status, afterUpdate.Status)
	assert.Equal(failed.TransactionTime, afterUpdate.TransactionTime)
	assert.Equal(failed.BenesAttributedToACO, afterUpdate.BenesAttributedToACO)

	// After all of these updates, the completed job should remain untouched
	completedRetr, err := r.repository.GetJobByID(ctx, completed.ID)
	assert.NoError(err)
	assert.Equal(completed.ACOID, completedRetr.ACOID)
	assert.Equal(completed.Status, completedRetr.Status)
	assert.Equal(completed.TransactionTime, completedRetr.TransactionTime)
	assert.Equal(completed.BenesAttributedToACO, completedRetr.BenesAttributedToACO)

	// Negative cases
	_, err = r.repository.GetJobByID(ctx, 0)
	assert.EqualError(err, "no job found for given id")

	err = r.repository.UpdateJobStatus(ctx, 0, models.JobStatusCompleted)
	assert.EqualError(err, "job was not updated, no match found")

	// Matching jobID, but mismatching job status
	err = r.repository.UpdateJobStatusCheckStatus(ctx, completed.ID, models.JobStatusFailed, models.JobStatusArchived)
	assert.EqualError(err, "job was not updated, no match found")

	err = r.repository.UpdateJobStatusCheckStatus(ctx, 0, models.JobStatusFailed, models.JobStatusArchived)
	assert.EqualError(err, "job was not updated, no match found")
}

// TestJobKeysMethods validates the CRUD operations associated with the job_keys table
func (r *RepositoryTestSuite) TestJobKeyMethods() {
	assert := r.Assert()
	ctx := context.Background()

	jobID, _ := safecast.ToUint(testUtils.CryptoRandInt31())
	jk1Filename := uuid.New()
	jk2Filename := uuid.New()
	queJobID := testUtils.CryptoRandInt63()
	queJobID1 := testUtils.CryptoRandInt63()

	jk1 := models.JobKey{JobID: jobID, QueJobID: &queJobID, FileName: jk1Filename, ResourceType: "ExplanationOfBenefit", BenesWithData: 10, BenesRetrievedPercent: 100}
	jk2 := models.JobKey{JobID: jobID, QueJobID: &queJobID1, FileName: jk2Filename, ResourceType: "Claim", BenesWithData: 20, BenesRetrievedPercent: 50}
	jk3 := models.JobKey{JobID: jobID}
	jkErrors := models.JobKey{JobID: jobID, FileName: (uuid.New() + "-error.ndjson")}
	jkWarning := models.JobKey{JobID: jobID, FileName: constants.WarningsAndInfoFileName}
	jkFailure := models.JobKey{JobID: jobID, FileName: constants.SubJobFailureFileName}
	j, e := safecast.ToUint(testUtils.CryptoRandInt31())
	assert.NoError(e)

	otherJobID := models.JobKey{JobID: j}

	assert.NoError(r.repository.CreateJobKey(ctx, jk1))
	assert.NoError(r.repository.CreateJobKeys(ctx, []models.JobKey{jk2, jk3, jkErrors, jkWarning, jkFailure}))
	assert.NoError(r.repository.CreateJobKey(ctx, otherJobID))

	count, fails, err := r.repository.GetJobKeyCount(ctx, jobID)
	assert.NoError(err)
	assert.Equal(4, count)
	assert.Equal(1, fails)

	count, fails, err = r.repository.GetJobKeyCount(ctx, otherJobID.JobID)
	assert.NoError(err)
	assert.Equal(1, count)
	assert.Equal(0, fails)

	count, fails, err = r.repository.GetJobKeyCount(ctx, 0)
	assert.NoError(err)
	assert.Equal(0, count)
	assert.Equal(0, fails)

	// verify GetJobKey and verify all fields were saved on CreateJobKey and CreateJobKeys
	jobKey1, err := r.repository.GetJobKey(ctx, jobID, queJobID)
	assert.NoError(err)
	assert.Equal(jobID, jobKey1.JobID)
	assert.Equal(jk1Filename, jobKey1.FileName)
	assert.Equal("ExplanationOfBenefit", jobKey1.ResourceType)
	assert.Equal(10, jobKey1.BenesWithData)
	assert.Equal(100, jobKey1.BenesRetrievedPercent)

	jobKey2, err := r.repository.GetJobKey(ctx, jobID, queJobID1)
	assert.NoError(err)
	assert.Equal(jobID, jobKey2.JobID)
	assert.Equal(jk2Filename, jobKey2.FileName)
	assert.Equal("Claim", jobKey2.ResourceType)
	assert.Equal(20, jobKey2.BenesWithData)
	assert.Equal(50, jobKey2.BenesRetrievedPercent)

	// verify proper error is returned when no job_key found
	_, err = r.repository.GetJobKey(ctx, jobID, -1)
	assert.EqualError(err, repository.ErrJobKeyNotFound.Error())

	// verify UpdateJobKey methods
	err = r.repository.UpdateJobKey(ctx, models.JobKey{})
	assert.ErrorContains(err, "ID, JobID, and QueJobID must all be set in order to update a job_key")
	err = r.repository.UpdateJobKey(ctx, models.JobKey{ID: 1})
	assert.ErrorContains(err, "ID, JobID, and QueJobID must all be set in order to update a job_key")
	err = r.repository.UpdateJobKey(ctx, models.JobKey{ID: 1, JobID: 1})
	assert.ErrorContains(err, "ID, JobID, and QueJobID must all be set in order to update a job_key")

	initJK := models.JobKey{
		ID:                    1,
		JobID:                 1,
		QueJobID:              &queJobID,
		FileName:              "test.ndjson",
		ResourceType:          "ExplanationOfBenefit",
		BenesWithData:         10,
		BenesRetrievedPercent: 100,
	}
	assert.NoError(r.repository.CreateJobKey(ctx, initJK))
	updatedJobKey, err := r.repository.GetJobKey(ctx, initJK.JobID, *initJK.QueJobID)
	assert.NoError(err)
	updateJK := initJK
	updateJK.ID = updatedJobKey.ID
	updateJK.FileName = "updated.ndjson"
	updateJK.ResourceType = "Claim"
	updateJK.BenesWithData = 20
	updateJK.BenesRetrievedPercent = 50
	assert.NoError(r.repository.UpdateJobKey(ctx, updateJK))

	// verify the update was successful
	expectantJK, err := r.repository.GetJobKey(ctx, initJK.JobID, *initJK.QueJobID)
	assert.NoError(err)
	assert.Equal("updated.ndjson", expectantJK.FileName)
	assert.Equal("Claim", expectantJK.ResourceType)
	assert.Equal(20, expectantJK.BenesWithData)
	assert.Equal(50, expectantJK.BenesRetrievedPercent)
}

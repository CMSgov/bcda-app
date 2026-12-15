package worker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pborman/uuid"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"github.com/testcontainers/testcontainers-go"

	"github.com/CMSgov/bcda-app/bcda/client"
	"github.com/CMSgov/bcda-app/bcda/constants"
	bcdaErrs "github.com/CMSgov/bcda-app/bcda/errors"
	"github.com/CMSgov/bcda-app/bcda/fhir"
	"github.com/CMSgov/bcda-app/bcda/fhir/stu3"
	"github.com/CMSgov/bcda-app/bcda/models"
	"github.com/CMSgov/bcda-app/bcda/models/postgres/postgrestest"
	"github.com/CMSgov/bcda-app/bcda/service"
	"github.com/CMSgov/bcda-app/bcda/testUtils"
	"github.com/CMSgov/bcda-app/bcda/utils"
	"github.com/CMSgov/bcda-app/bcdaworker/queueing/worker_types"
	"github.com/CMSgov/bcda-app/bcdaworker/repository"
	"github.com/CMSgov/bcda-app/bcdaworker/repository/postgres"
	"github.com/CMSgov/bcda-app/conf"
	"github.com/CMSgov/bcda-app/db"
	log "github.com/CMSgov/bcda-app/log"
	"github.com/ccoveille/go-safecast"
)

var oldLogger logrus.FieldLogger
var GlobalLogger *logrus.Logger

type WorkerTestSuite struct {
	suite.Suite
	testACO *models.ACO

	// test params
	jobID      int
	stagingDir string
	payloadDir string
	tempDir    string
	cclfFile   *models.CCLFFile

	dbContainer db.TestDatabaseContainer
	db          *sql.DB
	r           repository.Repository
	w           worker

	logctx context.Context
}

func (s *WorkerTestSuite) SetupSuite() {
	var err error
	s.dbContainer, err = db.NewTestDatabaseContainer()
	require.NoError(s.T(), err)

	tempDir, err := os.MkdirTemp("", "*")
	if err != nil {
		s.FailNow(err.Error())
	}

	conf.SetEnv(s.T(), "FHIR_PAYLOAD_DIR", fmt.Sprintf("%s/%s", tempDir, "PAYLOAD"))
	conf.SetEnv(s.T(), "FHIR_STAGING_DIR", fmt.Sprintf("%s/%s", tempDir, "STAGING"))
	conf.SetEnv(s.T(), "FHIR_TEMP_DIR", fmt.Sprintf("%s/%s", tempDir, "TEMP"))
	conf.SetEnv(s.T(), "BB_CLIENT_CERT_FILE", "../../shared_files/decrypted/bfd-dev-test-cert.pem")
	conf.SetEnv(s.T(), "BB_CLIENT_KEY_FILE", "../../shared_files/decrypted/bfd-dev-test-key.pem")
	conf.SetEnv(s.T(), "BB_CLIENT_CA_FILE", "../../shared_files/localhost.crt")

	// Set up the logger since we're using the real client
	client.SetLogger(log.Worker)
	oldLogger = log.Worker

	ctx := context.Background()
	newLogEntry := &log.StructuredLoggerEntry{Logger: log.Worker}
	s.logctx = context.WithValue(ctx, log.CtxLoggerKey, newLogEntry)
}

func (s *WorkerTestSuite) SetupTest() {
	var err error
	err = s.dbContainer.ExecuteDir("testdata/")
	require.NoError(s.T(), err)
	s.db, err = s.dbContainer.NewSqlDbConnection()
	require.NoError(s.T(), err)
	s.r = postgres.NewRepository(s.db)
	require.NoError(s.T(), err)
	cfg := service.Config{
		ACOConfigs:   []service.ACOConfig{{Pattern: "A1B2C"}}, // match ACO ID from testdata
		RunoutConfig: service.RunoutConfig{ClaimThruDate: "2025-12-31"},
	}
	err = cfg.ComputeFields()
	require.NoError(s.T(), err)
	s.w = *NewWorker(s.db, cfg)

	testACO, err := s.r.GetACOByUUID(s.T().Context(), uuid.Parse("abc1d24d-cd96-4d7d-a691-b0e8c88e67a5")) // match ACOs uuid from testdata
	require.NoError(s.T(), err)
	s.testACO = testACO

	s.jobID = generateUniqueJobID(s.T(), s.db, s.testACO.UUID)
	s.cclfFile = &models.CCLFFile{CCLFNum: 8, ACOCMSID: *s.testACO.CMSID, Timestamp: time.Now(), PerformanceYear: 19, Name: uuid.New()}
	s.stagingDir = fmt.Sprintf("%s/%d", conf.GetEnv("FHIR_STAGING_DIR"), s.jobID)
	s.payloadDir = fmt.Sprintf("%s/%d", conf.GetEnv("FHIR_PAYLOAD_DIR"), s.jobID)
	s.tempDir = fmt.Sprintf("%s/%s", conf.GetEnv("FHIR_TEMP_DIR"), uuid.NewRandom())

	postgrestest.CreateCCLFFile(s.T(), s.db, s.cclfFile)
	os.RemoveAll(s.stagingDir)

	if err := os.MkdirAll(s.stagingDir, os.ModePerm); err != nil {
		s.FailNow(err.Error())
	}
	if err := os.MkdirAll(s.payloadDir, os.ModePerm); err != nil {
		s.FailNow(err.Error())
	}
	if err := os.MkdirAll(s.tempDir, os.ModePerm); err != nil {
		s.FailNow(err.Error())
	}
}

func (s *WorkerTestSuite) SetupSubTest() {
	var err error
	s.db.Close() // restore the database state for subtests, since SetupTest also sets up db container
	err = s.dbContainer.RestoreSnapshot("Base")
	require.NoError(s.T(), err)
	err = s.dbContainer.ExecuteDir("testdata/")
	require.NoError(s.T(), err)
	s.db, err = s.dbContainer.NewSqlDbConnection()
	require.NoError(s.T(), err)
	s.r = postgres.NewRepository(s.db)
	require.NoError(s.T(), err)
	cfg := service.Config{
		ACOConfigs:   []service.ACOConfig{{Pattern: "A1B2C"}}, // match ACO ID from testdata
		RunoutConfig: service.RunoutConfig{ClaimThruDate: "2025-12-31"},
	}
	err = cfg.ComputeFields()
	require.NoError(s.T(), err)
	s.w = *NewWorker(s.db, cfg)
}

func (s *WorkerTestSuite) TearDownSubTest() {
	var err error
	err = s.db.Close()
	require.NoError(s.T(), err)
	err = s.dbContainer.RestoreSnapshot("Base")
	require.NoError(s.T(), err)
}

func (s *WorkerTestSuite) TearDownTest() {
	var err error
	err = s.db.Close()
	require.NoError(s.T(), err)
	err = s.dbContainer.RestoreSnapshot("Base")
	require.NoError(s.T(), err)

	os.RemoveAll(s.stagingDir)
}

func (s *WorkerTestSuite) TearDownSuite() {
	os.RemoveAll(conf.GetEnv("FHIR_STAGING_DIR"))
	os.RemoveAll(conf.GetEnv("FHIR_PAYLOAD_DIR"))
	os.RemoveAll(conf.GetEnv("FHIR_TEMP_DIR"))

	// Reset worker logger to original logger
	log.Worker = oldLogger

	defer func() {
		if err := testcontainers.TerminateContainer(s.dbContainer.Container); err != nil {
			s.T().Log(fmt.Errorf("failed to terminate container: %w", err))
		}
	}()
}

func TestWorkerTestSuite(t *testing.T) {
	suite.Run(t, new(WorkerTestSuite))
}

func (s *WorkerTestSuite) TestGetBlueButtonID_NonHappyPaths() {
	transactionTime := time.Now()
	bbc := &client.MockBlueButtonClient{}
	beneficiaryID := "abcdef12000"
	var cclfBeneficiaryIDs []string
	jobArgs := worker_types.JobEnqueueArgs{
		ID:              s.jobID,
		ResourceType:    "ExplanationOfBenefit",
		BeneficiaryIDs:  cclfBeneficiaryIDs,
		TransactionTime: transactionTime,
		ACOID:           s.testACO.UUID.String(),
	}
	bbc.MBI = &beneficiaryID
	cclfBeneficiary := models.CCLFBeneficiary{FileID: s.cclfFile.ID, MBI: beneficiaryID, BlueButtonID: beneficiaryID}
	postgrestest.CreateCCLFBeneficiary(s.T(), s.db, &cclfBeneficiary)
	cclfBeneficiaryIDs = append(cclfBeneficiaryIDs, strconv.FormatUint(uint64(cclfBeneficiary.ID), 10))
	jobArgs.BeneficiaryIDs = cclfBeneficiaryIDs

	tests := []struct {
		name        string
		patientJSON string
		expectedID  string
		err         error
	}{
		{"Hotfix success path", `
			{
				"id": "abcdef12000",
				"entry": [
					{
						"resource": {
							"identifier": [
								{
									"system": "http://terminology.hl7.org/CodeSystem/v2-0203",
									"value": "abcdef12000"
								}
							],
							"id": "abcdef12000"
						}
					}
				]
			}
		`, "abcdef12000", nil},
		{"Error handling for missing identifier", `{"id":"badID","entry":[]}`, "", errors.New("requested beneficiary not found, err: patient identifier not found for MBI")},
		{"Error handling for not found identifier", `{"id":"abcdef12000","entry":[{}]}`, "", errors.New("requested beneficiary not found, err: identifier not found")},
		{"Error handling for not found Blue Button identifier", `{"id":"abcdef12000","entry":[{"resource":{"identifier":[{"system":"us-mbi","value":"abcdef12000"}]}}]}`, "", errors.New("requested beneficiary not found, err: identifier not found in the identifiers")},
	}

	for _, tt := range tests {
		s.T().Run(tt.name, func(t *testing.T) {
			mockCall := bbc.On("GetPatientByMbi", cclfBeneficiary.MBI).Return(tt.patientJSON, nil)
			bbID, err := getBlueButtonID(bbc, beneficiaryID, jobArgs)
			if tt.err != nil {
				assert.Error(s.T(), err)
				assert.Equal(s.T(), fmt.Sprint(tt.err), fmt.Sprint(err))
			} else {
				assert.Equal(s.T(), tt.expectedID, bbID)
			}
			mockCall.Unset()
		})
	}
}

func (s *WorkerTestSuite) TestWriteResourcesToFile() {
	tests := []struct {
		resource                   string
		jobKeysCount               int
		fileCount                  int
		entriesCount               int
		expectedBenesWithDataCount int
		err                        error
	}{
		{"ExplanationOfBenefit", 1, 1, 33, 1, nil},
		{"Coverage", 1, 1, 3, 1, nil},
		{"Patient", 1, 1, 1, 1, nil},
		{"Claim", 1, 1, 1, 1, nil},
		{"ClaimResponse", 1, 1, 1, 1, nil},
		{"UnsupportedResource", 1, 0, 0, 0, errors.Errorf("unsupported resource")},
	}

	for _, tt := range tests {
		s.T().Run(tt.resource, func(t *testing.T) {
			ctx, jobArgs, bbc := SetupWriteResourceToFile(s, tt.resource)
			jobKeys, err := writeBBDataToFile(ctx, s.r, bbc, *s.testACO.CMSID, testUtils.CryptoRandInt63(), jobArgs, s.tempDir, s.w.cfg)
			if tt.err == nil {
				assert.NoError(s.T(), err)
			} else {
				assert.Error(s.T(), err)
			}
			files, err := os.ReadDir(s.tempDir)
			assert.NoError(s.T(), err)
			assert.Len(s.T(), jobKeys, tt.jobKeysCount)
			assert.Len(s.T(), files, tt.fileCount)
			if tt.err == nil {
				assert.Equal(s.T(), 100, jobKeys[0].BenesRetrievedPercent)
			} else {
				assert.Equal(s.T(), 0, jobKeys[0].BenesRetrievedPercent)
			}
			assert.Equal(s.T(), tt.expectedBenesWithDataCount, jobKeys[0].BenesWithData)
			VerifyFileContent(s.T(), files, tt.resource, tt.entriesCount, s.tempDir)
		})
	}
}

func SetupWriteResourceToFile(s *WorkerTestSuite, resource string) (context.Context, worker_types.JobEnqueueArgs, *client.MockBlueButtonClient) {
	bbc := client.MockBlueButtonClient{}
	since, transactionTime := time.Now().Add(-24*time.Hour).Format(time.RFC3339Nano), time.Now()
	claimsWindow := client.ClaimsWindow{Earliest: time.Now().Add(-365 * 24 * time.Hour), Latest: time.Now().Add(-180 * 24 * time.Hour)}
	jobArgs := worker_types.JobEnqueueArgs{ID: s.jobID, ResourceType: resource, Since: since, TransactionTime: transactionTime, ClaimsWindow: worker_types.ClaimsWindow(claimsWindow)}
	var cclfBeneficiaryIDs []string
	beneID := "a1000050699"
	bbc.MBI = &beneID
	cclfBeneficiary := models.CCLFBeneficiary{FileID: s.cclfFile.ID, MBI: beneID, BlueButtonID: beneID}
	postgrestest.CreateCCLFBeneficiary(s.T(), s.db, &cclfBeneficiary)
	cclfBeneficiaryIDs = append(cclfBeneficiaryIDs, strconv.FormatUint(uint64(cclfBeneficiary.ID), 10))
	jobArgs.BeneficiaryIDs = cclfBeneficiaryIDs
	ctx := context.Background()
	ctx = log.NewStructuredLoggerEntry(log.Worker, ctx)

	switch resource {
	case "ExplanationOfBenefit":
		bbc.On("GetPatientByMbi", cclfBeneficiary.MBI).Return(bbc.GetData("Patient", beneID))
		bbc.On("GetExplanationOfBenefit", jobArgs, beneID, claimsWindowMatcher(claimsWindow.Earliest, claimsWindow.Latest)).Return(bbc.GetBundleData("ExplanationOfBenefit", beneID))
	case "Coverage":
		bbc.On("GetPatientByMbi", cclfBeneficiary.MBI).Return(bbc.GetData("Patient", beneID))
		bbc.On("GetCoverage", jobArgs, beneID).Return(bbc.GetBundleData("Coverage", beneID))
	case "Patient":
		bbc.On("GetPatientByMbi", cclfBeneficiary.MBI).Return(bbc.GetData("Patient", beneID))
		bbc.On("GetPatient", jobArgs, beneID).Return(bbc.GetBundleData("Patient", beneID))
	case "Claim":
		bbc.On("GetPatientByMbi", cclfBeneficiary.MBI).Return(bbc.GetData("Patient", beneID))
		bbc.On("GetClaim", jobArgs, beneID, claimsWindowMatcher(claimsWindow.Earliest, claimsWindow.Latest)).Return(bbc.GetBundleData("Claim", beneID))
	case "ClaimResponse":
		bbc.On("GetPatientByMbi", cclfBeneficiary.MBI).Return(bbc.GetData("Patient", beneID))
		bbc.On("GetClaimResponse", jobArgs, beneID, claimsWindowMatcher(claimsWindow.Earliest, claimsWindow.Latest)).Return(bbc.GetBundleData("ClaimResponse", beneID))

	}
	return ctx, jobArgs, &bbc
}

func VerifyFileContent(t *testing.T, files []fs.DirEntry, resource string, expectedCount int, tempDir string) {
	for _, f := range files {
		filePath := fmt.Sprintf("%s/%s", tempDir, f.Name())
		file, err := os.Open(filePath)
		if err != nil {
			t.FailNow()
		}
		defer func() {
			assert.NoError(t, file.Close())
			assert.NoError(t, os.Remove(filePath))
		}()

		scanner := bufio.NewScanner(file)

		for i := 0; i < expectedCount; i++ {
			assert.True(t, scanner.Scan())
			var jsonOBJ map[string]interface{}
			err := json.Unmarshal(scanner.Bytes(), &jsonOBJ)
			assert.Nil(t, err)
			assert.Equal(t, resource, jsonOBJ["resourceType"])
			if resource == "ExplanationOfBenefit" || resource == "Coverage" {
				assert.NotNil(t, jsonOBJ["status"], "JSON should contain a value for `status`.")
				assert.NotNil(t, jsonOBJ["type"], "JSON should contain a value for `type`.")
			}
		}
		scan := scanner.Scan()
		assert.False(t, scan, "There should be only %d entries in the file.", expectedCount)
		assert.NoError(t, scanner.Err())
	}
}

func (s *WorkerTestSuite) TestWriteEmptyResourceToFile() {
	transactionTime := time.Now()

	bbc := client.MockBlueButtonClient{}
	beneficiaryID := "abcdef12000"
	var cclfBeneficiaryIDs []string

	bbc.MBI = &beneficiaryID
	cclfBeneficiary := models.CCLFBeneficiary{FileID: s.cclfFile.ID, MBI: beneficiaryID, BlueButtonID: beneficiaryID}
	postgrestest.CreateCCLFBeneficiary(s.T(), s.db, &cclfBeneficiary)
	cclfBeneficiaryIDs = append(cclfBeneficiaryIDs, strconv.FormatUint(uint64(cclfBeneficiary.ID), 10))

	bbc.On("GetPatientByMbi", cclfBeneficiary.MBI).Return(bbc.GetData("Patient", beneficiaryID))

	jobArgs := worker_types.JobEnqueueArgs{ID: s.jobID, ResourceType: "ExplanationOfBenefit", BeneficiaryIDs: cclfBeneficiaryIDs, TransactionTime: transactionTime, ACOID: s.testACO.UUID.String()}
	// Set up the mock function to return the expected values
	bbc.On("GetExplanationOfBenefit", jobArgs, "abcdef12000", client.ClaimsWindow{}).Return(bbc.GetBundleData("ExplanationOfBenefitEmpty", "abcdef12000"))
	jobKeys, err := writeBBDataToFile(s.logctx, s.r, &bbc, *s.testACO.CMSID, testUtils.CryptoRandInt63(), jobArgs, s.tempDir, s.w.cfg)
	assert.EqualValues(s.T(), "blank.ndjson", jobKeys[0].FileName)
	assert.NoError(s.T(), err)
}

func (s *WorkerTestSuite) TestWriteEOBDataToFilePartialBeneficiaryErrors() {
	transactionTime := time.Now()
	bbc := client.MockBlueButtonClient{}
	beneficiaryIDs := []string{"abcdef10000", "abcdef11000", "abcdef12000"}
	var cclfBeneficiaryIDs []string

	for i := 0; i < len(beneficiaryIDs); i++ {
		beneficiaryID := beneficiaryIDs[i]
		bbc.MBI = &beneficiaryID
		cclfBeneficiary := models.CCLFBeneficiary{FileID: s.cclfFile.ID, MBI: beneficiaryID, BlueButtonID: beneficiaryID}
		postgrestest.CreateCCLFBeneficiary(s.T(), s.db, &cclfBeneficiary)
		cclfBeneficiaryIDs = append(cclfBeneficiaryIDs, strconv.FormatUint(uint64(cclfBeneficiary.ID), 10))
		bbc.On("GetPatientByMbi", cclfBeneficiary.MBI).Return(bbc.GetData("Patient", beneficiaryID))
	}

	jobArgs := worker_types.JobEnqueueArgs{ID: s.jobID, ResourceType: "ExplanationOfBenefit", BeneficiaryIDs: cclfBeneficiaryIDs, TransactionTime: transactionTime, ACOID: s.testACO.UUID.String()}
	// Set up the mock function to return the expected values
	bbc.On("GetExplanationOfBenefit", jobArgs, "abcdef10000", claimsWindowMatcher()).Return(nil, errors.New("error"))
	bbc.On("GetExplanationOfBenefit", jobArgs, "abcdef11000", claimsWindowMatcher()).Return(nil, errors.New("error"))
	bbc.On("GetExplanationOfBenefit", jobArgs, "abcdef12000", claimsWindowMatcher()).Return(bbc.GetBundleData("ExplanationOfBenefit", "abcdef12000"))
	jobKeys, err := writeBBDataToFile(s.logctx, s.r, &bbc, *s.testACO.CMSID, testUtils.CryptoRandInt63(), jobArgs, s.tempDir, s.w.cfg)
	assert.NotEqual(s.T(), "blank.ndjson", jobKeys[0].FileName)
	assert.Contains(s.T(), jobKeys[1].FileName, "error.ndjson")
	assert.Equal(s.T(), 33, jobKeys[0].BenesRetrievedPercent)
	assert.Equal(s.T(), 1, jobKeys[0].BenesWithData)
	assert.Len(s.T(), jobKeys, 2)
	assert.NoError(s.T(), err)
	errorFilePath := fmt.Sprintf("%s/%s", s.tempDir, jobKeys[1].FileName)
	fData, err := os.ReadFile(errorFilePath)
	assert.NoError(s.T(), err)

	ooResp := fmt.Sprintf(`{"resourceType":"OperationOutcome","issue":[{"severity":"error","code":"not-found","diagnostics":"Error retrieving ExplanationOfBenefit for beneficiary MBI abcdef10000 in ACO %s"}]}
	{"resourceType":"OperationOutcome","issue":[{"severity":"error","code":"not-found","diagnostics":"Error retrieving ExplanationOfBenefit for beneficiary MBI abcdef11000 in ACO %s"}]}`, s.testACO.UUID, s.testACO.UUID)

	// Since our error file ends with a new line character, we need
	// to remove it in order so split OperationOutcome responses by newline character
	fData = fData[:len(fData)-1]
	assertEqualErrorFiles(s.T(), ooResp, string(fData))

	bbc.AssertExpectations(s.T())
}

func (s *WorkerTestSuite) TestWriteEOBDataToFileAllBeneficiaryErrorsWriteToErrorFile() {
	transactionTime := time.Now()

	var cclfBeneficiaryIDs []string
	beneficiaryIDs := []string{"a1000089833", "a1000065301", "a1000012463"}
	for i := 0; i < len(beneficiaryIDs); i++ {
		beneficiaryID := beneficiaryIDs[i]
		cclfBeneficiary := models.CCLFBeneficiary{FileID: s.cclfFile.ID, MBI: beneficiaryID, BlueButtonID: beneficiaryID}
		postgrestest.CreateCCLFBeneficiary(s.T(), s.db, &cclfBeneficiary)
		cclfBeneficiaryIDs = append(cclfBeneficiaryIDs, strconv.FormatUint(uint64(cclfBeneficiary.ID), 10))
	}

	jobArgs := worker_types.JobEnqueueArgs{ID: s.jobID, ResourceType: "ExplanationOfBenefit", BeneficiaryIDs: cclfBeneficiaryIDs, TransactionTime: transactionTime, ACOID: s.testACO.UUID.String()}
	bbc := client.MockBlueButtonClient{}
	// Set up the mock function to return the expected values

	bbc.On("GetExplanationOfBenefit", jobArgs, beneficiaryIDs[0], claimsWindowMatcher()).Return(nil, errors.New("error"))
	bbc.On("GetExplanationOfBenefit", jobArgs, beneficiaryIDs[1], claimsWindowMatcher()).Return(nil, errors.New("error"))
	bbc.On("GetExplanationOfBenefit", jobArgs, beneficiaryIDs[2], claimsWindowMatcher()).Return(nil, errors.New("error"))
	bbc.MBI = &beneficiaryIDs[0]
	bbc.On("GetPatientByMbi", beneficiaryIDs[0]).Return(bbc.GetData("Patient", beneficiaryIDs[0]))

	bbc.MBI = &beneficiaryIDs[1]
	bbc.On("GetPatientByMbi", beneficiaryIDs[1]).Return(bbc.GetData("Patient", beneficiaryIDs[1]))

	bbc.MBI = &beneficiaryIDs[2]
	bbc.On("GetPatientByMbi", beneficiaryIDs[2]).Return(bbc.GetData("Patient", beneficiaryIDs[2]))

	jobArgs.BeneficiaryIDs = cclfBeneficiaryIDs
	err := utils.CreateDir(s.tempDir)
	assert.NoError(s.T(), err)
	jobKeys, err := writeBBDataToFile(s.logctx, s.r, &bbc, *s.testACO.CMSID, testUtils.CryptoRandInt63(), jobArgs, s.tempDir, s.w.cfg)
	assert.NoError(s.T(), err)
	assert.Len(s.T(), jobKeys, 2)
	assert.Equal(s.T(), 0, jobKeys[0].BenesRetrievedPercent)
	assert.Equal(s.T(), 0, jobKeys[0].BenesWithData)

	files, err := os.ReadDir(s.tempDir)
	assert.NoError(s.T(), err)
	assert.Equal(s.T(), 2, len(files))

	errorFilePath := fmt.Sprintf("%s/%s", s.tempDir, files[0].Name())
	fData, err := os.ReadFile(errorFilePath)
	assert.NoError(s.T(), err)
	ooResp := fmt.Sprintf(`{"resourceType":"OperationOutcome","issue":[{"severity":"error","code":"not-found","diagnostics":"Error retrieving ExplanationOfBenefit for beneficiary MBI a1000089833 in ACO %s"}]}
	{"resourceType":"OperationOutcome","issue":[{"severity":"error","code":"not-found","diagnostics":"Error retrieving ExplanationOfBenefit for beneficiary MBI a1000065301 in ACO %s"}]}
	{"resourceType":"OperationOutcome","issue":[{"severity":"error","code":"not-found","diagnostics":"Error retrieving ExplanationOfBenefit for beneficiary MBI a1000012463 in ACO %s"}]}`, s.testACO.UUID, s.testACO.UUID, s.testACO.UUID)

	// Since our error file ends with a new line character, we need
	// to remove it in order so split OperationOutcome responses by newline character
	fData = fData[:len(fData)-1]
	d := string(fData)
	assertEqualErrorFiles(s.T(), ooResp, d)

	// Assert cmsID and jobID fields are being added to the logs
	bbc.AssertExpectations(s.T())

}

func (s *WorkerTestSuite) TestWriteEOBDataToFile_BlueButtonIDNotFound() {
	mbis := []string{"a1000000001", "a1000000002", "a1000000008", "a1000000009"}
	var cclfBeneficiaryIDs []string
	for i := 0; i < len(mbis); i++ {
		mbi := mbis[i]
		cclfBeneficiary := models.CCLFBeneficiary{FileID: s.cclfFile.ID, MBI: mbi, BlueButtonID: ""}
		postgrestest.CreateCCLFBeneficiary(s.T(), s.db, &cclfBeneficiary)
		cclfBeneficiaryIDs = append(cclfBeneficiaryIDs, strconv.FormatUint(uint64(cclfBeneficiary.ID), 10))
	}

	bbc := client.MockBlueButtonClient{}
	// good mbis (return found bene)
	bbc.On("GetPatientByMbi", "a1000000001").Return(bbc.GetData("Patient", "a1000000001"))
	bbc.On("GetPatientByMbi", "a1000000002").Return(bbc.GetData("Patient", "a1000000002"))
	// bad mbis (return not found)
	bbc.On("GetPatientByMbi", "a1000000008").Return("", &bcdaErrs.RequestedBeneficiaryNotFoundError{Msg: "patient identifier not found for MBI"})
	bbc.On("GetPatientByMbi", "a1000000009").Return("", &bcdaErrs.RequestedBeneficiaryNotFoundError{Msg: "patient identifier not found for MBI"})

	jobArgs := worker_types.JobEnqueueArgs{ID: s.jobID, ResourceType: "ExplanationOfBenefit", BeneficiaryIDs: cclfBeneficiaryIDs, TransactionTime: time.Now(), ACOID: s.testACO.UUID.String()}
	jobKeys, err := writeBBDataToFile(s.logctx, s.r, &bbc, *s.testACO.CMSID, testUtils.CryptoRandInt63(), jobArgs, s.tempDir, s.w.cfg)

	assert.Len(s.T(), jobKeys, 2)
	assert.Equal(s.T(), jobKeys[0].FileName, "blank.ndjson")
	assert.Contains(s.T(), jobKeys[1].FileName, "-error.ndjson")
	assert.Nil(s.T(), err)

	files, err := os.ReadDir(s.tempDir)
	assert.NoError(s.T(), err)
	assert.Equal(s.T(), 2, len(files))

	dataFilePath := fmt.Sprintf("%s/%s", s.tempDir, files[1].Name())
	d, err := os.ReadFile(dataFilePath)
	if err != nil {
		s.FailNow(err.Error())
	}
	// Should be empty
	s.Empty(d)

	errorFilePath := fmt.Sprintf("%s/%s", s.tempDir, files[0].Name())
	d, err = os.ReadFile(errorFilePath)
	if err != nil {
		s.FailNow(err.Error())
	}

	errorFileScanner := bufio.NewScanner(bytes.NewReader(d))
	for _, cclfBeneID := range cclfBeneficiaryIDs {
		beneID, err := strconv.ParseUint(cclfBeneID, 10, 64)
		assert.NoError(s.T(), err)
		cclfBeneficiary, err := s.r.GetCCLFBeneficiaryByID(context.Background(), uint(beneID))
		assert.NoError(s.T(), err)
		assert.True(s.T(), errorFileScanner.Scan())
		var jsonObj map[string]interface{}
		err = json.Unmarshal(errorFileScanner.Bytes(), &jsonObj)
		assert.NoError(s.T(), err)
		assert.Equal(s.T(), "OperationOutcome", jsonObj["resourceType"])
		issues := jsonObj["issue"].([]interface{})
		issue := issues[0].(map[string]interface{})
		assert.Equal(s.T(), "error", issue["severity"])
		assert.Equal(s.T(), "not-found", issue["code"])
		assert.Equal(s.T(), fmt.Sprintf("Error retrieving BlueButton ID for cclfBeneficiary MBI %s", cclfBeneficiary.MBI), issue["diagnostics"])
	}
	assert.False(s.T(), errorFileScanner.Scan(), "There should be only 2 entries in the file.")

	bbc.AssertExpectations(s.T())
}

func (s *WorkerTestSuite) TestBBWriteDataToFile_SharedEndpoint() {
	cfg := service.Config{
		ACOConfigs:   []service.ACOConfig{{Pattern: "DPC-1", SharedExport: true}}, // match Shared Export ACO ID from testdata
		RunoutConfig: service.RunoutConfig{ClaimThruDate: "2025-12-31"},
	}
	err := cfg.ComputeFields()
	require.NoError(s.T(), err)

	s.T().Run("happy path", func(t *testing.T) {
		testACO, err := s.r.GetACOByUUID(s.T().Context(), uuid.Parse("def1d24d-cd96-4d7d-a691-b0e8c88e67a5"))
		require.NoError(s.T(), err)
		s.testACO = testACO
		// following the setup from SetupWriteResourceToFile()
		bbc := &client.MockBlueButtonClient{}
		beneID := "a1000050699"
		bbc.MBI = &beneID
		bbc.On("GetPatientByMbi", beneID).Return(bbc.GetData("Patient", beneID))
		bbc.On("GetExplanationOfBenefit", mock.Anything, beneID, mock.Anything).Return(bbc.GetBundleData("ExplanationOfBenefit", beneID))
		jobArgs := worker_types.JobEnqueueArgs{
			CMSID:          "DPC-1",
			BeneficiaryIDs: []string{beneID},
			ResourceType:   "ExplanationOfBenefit",
		}

		jobKeys, err := writeBBDataToFile(s.T().Context(), s.r, bbc, *s.testACO.CMSID, testUtils.CryptoRandInt63(), jobArgs, s.tempDir, cfg)

		assert.NoError(s.T(), err)
		files, err := os.ReadDir(s.tempDir)
		assert.NoError(s.T(), err)
		assert.Len(s.T(), jobKeys, 1)
		assert.Len(s.T(), files, 1)
		assert.Equal(s.T(), 100, jobKeys[0].BenesRetrievedPercent)
		assert.Equal(s.T(), 1, jobKeys[0].BenesWithData)
		VerifyFileContent(s.T(), files, "ExplanationOfBenefit", 33, s.tempDir)
	})

	s.T().Run("fails to get bene ID should return empty and error files", func(t *testing.T) {
		testACO, err := s.r.GetACOByUUID(s.T().Context(), uuid.Parse("def1d24d-cd96-4d7d-a691-b0e8c88e67a5"))
		require.NoError(s.T(), err)
		s.testACO = testACO
		bbc := &client.MockBlueButtonClient{}
		bbc.On("GetPatientByMbi", "1234").Return("", errors.New("get-patient-error"))
		jobArgs := worker_types.JobEnqueueArgs{
			CMSID:          "DPC-1",
			BeneficiaryIDs: []string{"1234"},
			ResourceType:   "ExplanationOfBenefit",
		}

		jobKeys, err := writeBBDataToFile(s.T().Context(), s.r, bbc, *s.testACO.CMSID, testUtils.CryptoRandInt63(), jobArgs, s.tempDir, cfg)

		assert.NoError(s.T(), err)
		assert.Len(s.T(), jobKeys, 2)
		assert.Equal(s.T(), 0, jobKeys[0].BenesRetrievedPercent)
		assert.Equal(s.T(), 0, jobKeys[0].BenesWithData)
		assert.Equal(s.T(), "blank.ndjson", jobKeys[0].FileName)
		assert.Equal(s.T(), 0, jobKeys[1].BenesRetrievedPercent)
		assert.Equal(s.T(), 0, jobKeys[1].BenesWithData)
		assert.Contains(s.T(), jobKeys[1].FileName, "-error.ndjson")
	})
}

func (s *WorkerTestSuite) TestAppendErrorToFile() {
	appendErrorToFile(s.logctx, s.testACO.UUID.String(),
		stu3.IssueTypeCodeException,
		"", "", s.tempDir)

	filePath := fmt.Sprintf("%s/%s-error.ndjson", s.tempDir, s.testACO.UUID)
	fData, err := os.ReadFile(filePath)
	assert.NoError(s.T(), err)

	type oo struct {
		ResourceType string `json:"resourceType"`
		Issues       []struct {
			Severity string `json:"severity"`
		} `json:"issue"`
	}
	var obj oo
	assert.NoError(s.T(), json.Unmarshal(fData, &obj))
	assert.Equal(s.T(), "OperationOutcome", obj.ResourceType)
	assert.Equal(s.T(), "error", obj.Issues[0].Severity)

	os.Remove(filePath)
}

func (s *WorkerTestSuite) TestProcessJobEOB() {
	j := models.Job{
		ACOID:                uuid.Parse(constants.TestACOID),
		RequestURL:           "/api/v1/ExplanationOfBenefit/$export",
		Status:               models.JobStatusPending,
		JobCount:             1,
		BenesAttributedToACO: 19,
	}
	postgrestest.CreateJobs(s.T(), s.db, &j)

	complete, err := CheckJobCompleteAndCleanup(s.logctx, s.r, j.ID, s.stagingDir, s.payloadDir)
	assert.Nil(s.T(), err)
	assert.False(s.T(), complete)

	id, _ := safecast.ToInt(j.ID)
	jobArgs := worker_types.JobEnqueueArgs{
		ID:             id,
		ACOID:          j.ACOID.String(),
		BeneficiaryIDs: []string{"10000", "11000"},
		ResourceType:   "ExplanationOfBenefit",
		BBBasePath:     constants.TestFHIRPath,
		TransactionID:  uuid.New(),
	}

	err = s.w.ProcessJob(s.logctx, testUtils.CryptoRandInt63(), j, jobArgs)
	assert.Nil(s.T(), err)

	_, err = CheckJobCompleteAndCleanup(s.logctx, s.r, j.ID, s.stagingDir, s.payloadDir)
	assert.Nil(s.T(), err)
	completedJob, err := s.r.GetJobByID(context.Background(), j.ID)
	assert.Nil(s.T(), err)
	assert.Equal(s.T(), j.BenesAttributedToACO, completedJob.BenesAttributedToACO)
	// As this test actually connects to BB, we can't be sure it will succeed
	assert.Contains(s.T(), []models.JobStatus{models.JobStatusFailed, models.JobStatusCompleted}, completedJob.Status)
}

func (s *WorkerTestSuite) TestProcessJobUpdateJobCheckStatus() {
	j := models.Job{
		ACOID:      uuid.Parse(constants.TestACOID),
		RequestURL: "/api/v1/ExplanationOfBenefit/$export",
		Status:     models.JobStatusPending,
		JobCount:   1,
	}

	id, _ := safecast.ToInt(j.ID)
	jobArgs := worker_types.JobEnqueueArgs{
		ID:             id,
		ACOID:          j.ACOID.String(),
		BeneficiaryIDs: []string{"10000", "11000"},
		ResourceType:   "ExplanationOfBenefit",
		BBBasePath:     constants.TestFHIRPath,
	}
	r := &repository.MockRepository{}
	defer r.AssertExpectations(s.T())
	r.On("GetACOByUUID", testUtils.CtxMatcher, j.ACOID).Return(s.testACO, nil)

	rid, _ := safecast.ToUint(j.ID)

	r.On("UpdateJobStatusCheckStatus", testUtils.CtxMatcher, rid, models.JobStatusPending, models.JobStatusInProgress).Return(errors.New("failure"))
	w := &worker{r: r, cfg: s.w.cfg}
	err := w.ProcessJob(s.logctx, testUtils.CryptoRandInt63(), j, jobArgs)
	assert.NotNil(s.T(), err)

}

func (s *WorkerTestSuite) TestProcessJobACOUUID() {
	ctx := context.Background()
	j := models.Job{
		ACOID:      uuid.Parse(constants.TestACOID),
		RequestURL: "/api/v1/ExplanationOfBenefit/$export",
		Status:     models.JobStatusPending,
		JobCount:   1,
	}

	id, _ := safecast.ToInt(j.ID)
	jobArgs := worker_types.JobEnqueueArgs{
		ID:             id,
		ACOID:          j.ACOID.String(),
		BeneficiaryIDs: []string{"10000", "11000"},
		ResourceType:   "ExplanationOfBenefit",
		BBBasePath:     constants.TestFHIRPath,
	}

	r := &repository.MockRepository{}
	defer r.AssertExpectations(s.T())
	r.On("GetACOByUUID", testUtils.CtxMatcher, j.ACOID).Return(nil, repository.ErrJobNotFound)
	w := &worker{r: r, cfg: s.w.cfg}
	err := w.ProcessJob(ctx, testUtils.CryptoRandInt63(), j, jobArgs)
	assert.NotNil(s.T(), err)

}

func (s *WorkerTestSuite) TestCreateDir() {
	err := utils.CreateDir("/proc/invalid_path") //non-existant dir
	assert.Error(s.T(), err)
	err = utils.CreateDir("2") //fine
	assert.NoError(s.T(), err)
}

func TestProcessJob_ExportDirPermissions(t *testing.T) {
	baseDir := t.TempDir()
	sharedStagingDir := filepath.Join(baseDir, "staging")
	sharedExportDir := filepath.Join(baseDir, "export")
	fhirStagingDir := filepath.Join(baseDir, "fhir_staging")
	fhirPayloadDir := filepath.Join(baseDir, "fhir_payload")
	fhirTempDir := filepath.Join(baseDir, "fhir_temp")

	setConfEnv := func(key, val string) {
		prev, ok := conf.LookupEnv(key)
		t.Cleanup(func() {
			if ok {
				conf.SetEnv(t, key, prev)
			} else {
				conf.UnsetEnv(t, key)
			}
		})
		conf.SetEnv(t, key, val)
	}

	setConfEnv("SHARED_EXPORT_STAGING_DIR", sharedStagingDir)
	setConfEnv("SHARED_EXPORT_DIR", sharedExportDir)
	setConfEnv("FHIR_STAGING_DIR", fhirStagingDir)
	setConfEnv("FHIR_PAYLOAD_DIR", fhirPayloadDir)
	setConfEnv("FHIR_TEMP_DIR", fhirTempDir)
	setConfEnv("BB_CLIENT_CERT_FILE", "../../shared_files/decrypted/bfd-dev-test-cert.pem")
	setConfEnv("BB_CLIENT_KEY_FILE", "../../shared_files/decrypted/bfd-dev-test-key.pem")
	setConfEnv("BB_CLIENT_CA_FILE", "../../shared_files/localhost.crt")

	cfg := service.Config{
		ACOConfigs: []service.ACOConfig{
			{Pattern: "DPC-1", SharedExport: true},
			{Pattern: "A1B2C", SharedExport: false},
		},
		RunoutConfig: service.RunoutConfig{ClaimThruDate: "2025-12-31"},
	}
	require.NoError(t, cfg.ComputeFields())

	prevLogger := client.GetLogger()
	client.SetLogger(log.Worker)
	t.Cleanup(func() { client.SetLogger(prevLogger) })

	ctx := context.WithValue(context.Background(), log.CtxLoggerKey, &log.StructuredLoggerEntry{Logger: log.Worker})

	type expectedDir struct {
		path string
		perm os.FileMode
	}

	tests := []struct {
		name             string
		cmsID            string
		requestingSystem string
		jobID            int
		expectedDirs     []expectedDir
	}{
		{
			name:             "shared export creates 0755 payload directories and 0744 staging directory",
			cmsID:            "DPC-1",
			requestingSystem: "dpc",
			jobID:            9001,
			expectedDirs: []expectedDir{
				{path: filepath.Join(sharedStagingDir, "9001"), perm: 0744},
				{path: filepath.Join(sharedExportDir, "dpc"), perm: 0755},
				{path: filepath.Join(sharedExportDir, "dpc", "9001"), perm: 0755},
			},
		},
		{
			name:  "non-shared export creates 0744 directories",
			cmsID: "A1B2C",
			jobID: 9002,
			expectedDirs: []expectedDir{
				{path: filepath.Join(fhirStagingDir, "9002"), perm: 0744},
				{path: filepath.Join(fhirPayloadDir, "9002"), perm: 0744},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			acoID := uuid.NewRandom()
			j := models.Job{
				ID:     uint(tt.jobID), // #nosec G115 -- test constant
				ACOID:  acoID,
				Status: models.JobStatusPending,
			}
			cmsID := tt.cmsID
			r := &repository.MockRepository{}
			defer r.AssertExpectations(t)
			r.On("GetACOByUUID", testUtils.CtxMatcher, acoID).Return(&models.ACO{UUID: acoID, CMSID: &cmsID}, nil)
			r.On("UpdateJobStatusCheckStatus", testUtils.CtxMatcher, j.ID, models.JobStatusPending, models.JobStatusInProgress).Return(nil)

			w := &worker{r: r, cfg: cfg}
			jobArgs := worker_types.JobEnqueueArgs{
				ID:               tt.jobID,
				ACOID:            acoID.String(),
				CMSID:            tt.cmsID,
				RequestingSystem: tt.requestingSystem,
				ResourceType:     "Unsupported", // stop right after creating directories
				BBBasePath:       constants.TestFHIRPath,
			}

			err := w.ProcessJob(ctx, 1, j, jobArgs)
			assert.ErrorContains(t, err, "unsupported resource type requested")

			for _, dir := range tt.expectedDirs {
				info, statErr := os.Stat(dir.path)
				require.NoError(t, statErr)
				assert.Equal(t, dir.perm, info.Mode().Perm(), "unexpected permissions for %s", dir.path)
			}
		})
	}
}

func (s *WorkerTestSuite) TestCompressFilesGzipLevel() {
	//In short, none of these should produce errors when being run.
	tempDir1, err := os.MkdirTemp("", "*")
	if err != nil {
		s.FailNow(err.Error())
	}
	tempDir2, err := os.MkdirTemp("", "*")
	if err != nil {
		s.FailNow(err.Error())
	}

	os.Setenv("COMPRESSION_LEVEL", "potato")
	err = compressFiles(s.logctx, tempDir1, tempDir2)
	assert.NoError(s.T(), err)

	os.Setenv("COMPRESSION_LEVEL", "1")
	err = compressFiles(s.logctx, tempDir1, tempDir2)
	assert.NoError(s.T(), err)

	os.Setenv("COMPRESSION_LEVEL", "11")
	err = compressFiles(s.logctx, tempDir1, tempDir2)
	assert.NoError(s.T(), err)

}

func (s *WorkerTestSuite) TestCompressFiles() {
	//negative cases.
	err := compressFiles(s.logctx, "/", "fake_dir")
	assert.Error(s.T(), err)
	err = compressFiles(s.logctx, "/proc/fakedir", "fake_dir")
	assert.Error(s.T(), err)

	//positive case, create two temporary directories + a file, and move a file between them.
	tempDir1, err := os.MkdirTemp("", "*")
	if err != nil {
		s.FailNow(err.Error())
	}
	tempDir2, err := os.MkdirTemp("", "*")
	if err != nil {
		s.FailNow(err.Error())
	}
	_, err = os.CreateTemp(tempDir1, "")
	if err != nil {
		s.FailNow(err.Error())
	}
	err = compressFiles(s.logctx, tempDir1, tempDir2)
	assert.NoError(s.T(), err)
	files, _ := os.ReadDir(tempDir2)
	assert.Len(s.T(), files, 1)
	files, _ = os.ReadDir(tempDir1)
	assert.Len(s.T(), files, 1)

	//One more negative case, when the destination is not able to be moved.
	err = compressFiles(s.logctx, tempDir2, "/proc/fakedir")
	assert.Error(s.T(), err)

}

func (s *WorkerTestSuite) TestProcessJob_NoBBClient() {
	j := models.Job{
		ACOID:      uuid.Parse(constants.TestACOID),
		RequestURL: "/api/v1/Patient/$export",
		Status:     "Pending",
		JobCount:   1,
	}
	postgrestest.CreateJobs(s.T(), s.db, &j)
	defer postgrestest.DeleteJobByID(s.T(), s.db, j.ID)

	id, _ := safecast.ToInt(j.ID)
	jobArgs := worker_types.JobEnqueueArgs{
		ID:             id,
		ACOID:          j.ACOID.String(),
		BeneficiaryIDs: []string{},
		ResourceType:   "Patient",
		BBBasePath:     constants.TestFHIRPath,
	}

	origBBCert := conf.GetEnv("BB_CLIENT_CERT_FILE")
	defer conf.SetEnv(s.T(), "BB_CLIENT_CERT_FILE", origBBCert)
	conf.UnsetEnv(s.T(), "BB_CLIENT_CERT_FILE")

	assert.Contains(s.T(), s.w.ProcessJob(s.logctx, testUtils.CryptoRandInt63(), j, jobArgs).Error(), "could not create Blue Button client")
}

func (s *WorkerTestSuite) TestJobCancelledTerminalStatus() {
	j := models.Job{
		ACOID:      uuid.Parse(constants.TestACOID),
		RequestURL: "/api/v1/Patient/$export",
		Status:     models.JobStatusCancelled,
		JobCount:   1,
	}
	postgrestest.CreateJobs(s.T(), s.db, &j)

	id, _ := safecast.ToInt(j.ID)
	jobArgs := worker_types.JobEnqueueArgs{
		ID:             id,
		ACOID:          j.ACOID.String(),
		BeneficiaryIDs: []string{"10000", "11000"},
		ResourceType:   "ExplanationOfBenefit",
		BBBasePath:     constants.TestFHIRPath,
	}

	processJobErr := s.w.ProcessJob(s.logctx, testUtils.CryptoRandInt63(), j, jobArgs)
	require.NoError(s.T(), processJobErr)
	completedJob, err := s.r.GetJobByID(s.logctx, j.ID)
	require.NoError(s.T(), err)
	require.NotEmpty(s.T(), completedJob)

	// cancelled parent job status should not update
	assert.Equal(s.T(), models.JobStatusCancelled, completedJob.Status)
}

func (s *WorkerTestSuite) TestProcessJobInvalidDirectory() {
	tests := []struct {
		name        string
		stagingFail bool
		payloadFail bool
		tempDirFail bool
	}{
		{"TempDirFailure", false, false, true},
		{"StagingDirFailure", true, false, false},
		{"PayloadDirFailure", false, true, false},
		{"NoFailure", false, false, false},
	}

	for _, tt := range tests {
		s.T().Run(tt.name, func(t *testing.T) {
			// Use multiple defers to ensure that the conf.GetEnv gets evaluated prior to us
			// modifying the value.
			defer conf.SetEnv(s.T(), "FHIR_STAGING_DIR", conf.GetEnv("FHIR_STAGING_DIR"))
			defer conf.SetEnv(s.T(), "FHIR_PAYL0AD_DIR", conf.GetEnv("FHIR_PAYL0AD_DIR"))
			defer conf.SetEnv(s.T(), "FHIR_TEMP_DIR", conf.GetEnv("FHIR_TEMP_DIR"))
			staging, err := os.MkdirTemp("", "*")
			assert.NoError(s.T(), err)
			payload, err := os.MkdirTemp("", "*")
			assert.NoError(s.T(), err)
			tmp, err := os.MkdirTemp("", "*")
			assert.NoError(s.T(), err)
			if tt.stagingFail {
				staging = "/proc/invalid_path"
			}
			if tt.payloadFail {
				payload = "/proc/invalid_path"
			}
			if tt.tempDirFail {
				tmp = "/proc/invalid_path"
			}

			conf.SetEnv(s.T(), "FHIR_STAGING_DIR", staging)
			conf.SetEnv(s.T(), "FHIR_PAYLOAD_DIR", payload)
			conf.SetEnv(s.T(), "FHIR_TEMP_DIR", tmp)

			j := models.Job{
				ACOID:      uuid.Parse(constants.TestACOID),
				RequestURL: "/api/v1/Patient/$export",
				Status:     models.JobStatusInProgress,
				JobCount:   1,
			}
			postgrestest.CreateJobs(s.T(), s.db, &j)

			id, _ := safecast.ToInt(j.ID)
			jobArgs := worker_types.JobEnqueueArgs{
				ID:             id,
				ACOID:          j.ACOID.String(),
				BeneficiaryIDs: []string{"10000", "11000"},
				ResourceType:   "ExplanationOfBenefit",
				BBBasePath:     constants.TestFHIRPath,
			}

			processJobErr := s.w.ProcessJob(s.logctx, testUtils.CryptoRandInt63(), j, jobArgs)

			// cancelled parent job status should not update after failed queuejob
			if tt.payloadFail || tt.stagingFail || tt.tempDirFail {
				assert.Contains(s.T(), processJobErr.Error(), "could not create")
			} else {
				assert.NoError(s.T(), processJobErr)
			}

		})
	}

}

func (s *WorkerTestSuite) TestCheckJobCompleteAndCleanup() {
	stagingPath, err := os.MkdirTemp("", "test-tmp-dir-*")
	assert.NoError(s.T(), err)
	defer os.RemoveAll(stagingPath)
	payloadPath, err := os.MkdirTemp("", "test-tmp-dir-*")
	assert.NoError(s.T(), err)
	defer os.RemoveAll(payloadPath)

	tests := []struct {
		name      string
		status    models.JobStatus
		jobCount  int
		jobKeys   int
		completed bool
	}{
		{"PendingButComplete", models.JobStatusPending, 1, 1, true},
		{"PendingNotComplete", models.JobStatusPending, 10, 1, false},
		{"AlreadyCompleted", models.JobStatusCompleted, 1, 1, true},
		{"Cancelled", models.JobStatusCancelled, 1, 1, true},
		{"Failed", models.JobStatusFailed, 1, 1, true},
	}

	for _, tt := range tests {
		s.T().Run(tt.name, func(t *testing.T) {
			randInt64, err := cryptoRandInt64()
			if err != nil {
				s.FailNow("Failed to generate random int64")
			}
			jobID, _ := safecast.ToUint(randInt64)

			sDir := fmt.Sprintf("%s/%d", stagingPath, jobID)
			pDir := fmt.Sprintf("%s/test-system/%d", payloadPath, jobID)

			assert.NoError(t, os.MkdirAll(sDir, os.ModePerm))
			defer os.RemoveAll(sDir)
			assert.NoError(t, os.MkdirAll(pDir, os.ModePerm))
			defer os.RemoveAll(pDir)

			f, err := os.CreateTemp(sDir, "tmp-*")
			assert.NoError(t, err)
			assert.NoError(t, f.Close())

			j := &models.Job{ID: jobID, Status: tt.status, JobCount: tt.jobCount}
			repository := &repository.MockRepository{}
			defer repository.AssertExpectations(t)
			repository.On("GetJobByID", testUtils.CtxMatcher, jobID).Return(j, nil)

			// A job previously marked as a terminal status (Completed, Cancelled, or Failed) will bypass all of these calls
			if !isTerminalStatus(tt.status) {
				repository.On("GetJobKeyCount", testUtils.CtxMatcher, jobID).Return(tt.jobKeys, nil)
				if tt.completed {
					repository.On("UpdateJobStatus", testUtils.CtxMatcher, j.ID, models.JobStatusCompleted).
						Return(nil)
				}
			}

			completed, err := CheckJobCompleteAndCleanup(s.logctx, repository, jobID, sDir, pDir)
			assert.NoError(t, err)
			assert.Equal(t, tt.completed, completed)

			// Terminal Status job should've bypassed all of these calls. Therefore any data will remain.
			if tt.completed && !isTerminalStatus(tt.status) {
				_, err := os.Stat(sDir)
				assert.True(t, os.IsNotExist(err))
			}
		})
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

func (s *WorkerTestSuite) TestValidateJob() {
	ctx := context.Background()
	r := &repository.MockRepository{}
	w := &worker{r: r, cfg: s.w.cfg}

	noBasePath := worker_types.JobEnqueueArgs{ID: int(testUtils.CryptoRandInt31())}
	jobNotFound := worker_types.JobEnqueueArgs{ID: int(testUtils.CryptoRandInt31()), BBBasePath: uuid.New()}
	dbErr := worker_types.JobEnqueueArgs{ID: int(testUtils.CryptoRandInt31()), BBBasePath: uuid.New()}
	jobCancelled := worker_types.JobEnqueueArgs{ID: int(testUtils.CryptoRandInt31()), BBBasePath: uuid.New()}
	jobFailed := worker_types.JobEnqueueArgs{ID: int(testUtils.CryptoRandInt31()), BBBasePath: uuid.New()}
	validJob := worker_types.JobEnqueueArgs{ID: int(testUtils.CryptoRandInt31()), BBBasePath: uuid.New()}

	jobNotFoundId, err := safecast.ToUint(jobNotFound.ID)
	assert.NoError(s.T(), err)
	dbErrId, err := safecast.ToUint(dbErr.ID)
	assert.NoError(s.T(), err)
	jobCancelledId, err := safecast.ToUint(jobCancelled.ID)
	assert.NoError(s.T(), err)
	jobFailedId, err := safecast.ToUint(jobFailed.ID)
	assert.NoError(s.T(), err)
	validJobId, err := safecast.ToUint(validJob.ID)
	assert.NoError(s.T(), err)

	r.On("GetJobByID", testUtils.CtxMatcher, jobNotFoundId).Return(nil, repository.ErrJobNotFound)
	r.On("GetJobByID", testUtils.CtxMatcher, dbErrId).Return(nil, fmt.Errorf("some db error"))
	r.On("GetJobByID", testUtils.CtxMatcher, jobCancelledId).
		Return(&models.Job{ID: jobCancelledId, Status: models.JobStatusCancelled}, nil)
	r.On("GetJobByID", testUtils.CtxMatcher, jobFailedId).
		Return(&models.Job{ID: jobCancelledId, Status: models.JobStatusFailed}, nil)
	r.On("GetJobByID", testUtils.CtxMatcher, validJobId).
		Return(&models.Job{ID: validJobId, Status: models.JobStatusPending}, nil)

	r.On("GetJobKey", testUtils.CtxMatcher, validJobId, int64(0)).
		Return(nil, repository.ErrJobKeyNotFound)
	// Return existing job key, indicating que job was already processed.
	r.On("GetJobKey", testUtils.CtxMatcher, validJobId, int64(1)).
		Return(&models.JobKey{ID: validJobId}, nil)
	r.On("GetJobKey", testUtils.CtxMatcher, validJobId, int64(2)).
		Return(nil, fmt.Errorf("some db error"))

	defer func() {
		r.AssertExpectations(s.T())
		// Shouldn't be called because we already determined the job is invalid
		id, _ := safecast.ToUint(noBasePath.ID)
		r.AssertNotCalled(s.T(), "GetJobByID", testUtils.CtxMatcher, id)
	}()

	j, err := w.ValidateJob(ctx, 0, noBasePath)
	assert.Nil(s.T(), j)
	assert.Contains(s.T(), err.Error(), ErrNoBasePathSet.Error())

	j, err = w.ValidateJob(ctx, 0, jobNotFound)
	assert.Nil(s.T(), j)
	assert.Contains(s.T(), err.Error(), ErrParentJobNotFound.Error())

	j, err = w.ValidateJob(ctx, 0, dbErr)
	assert.Nil(s.T(), j)
	assert.Contains(s.T(), err.Error(), "some db error")

	j, err = w.ValidateJob(ctx, 0, jobCancelled)
	assert.Nil(s.T(), j)
	assert.Contains(s.T(), err.Error(), ErrParentJobCancelled.Error())

	j, err = w.ValidateJob(ctx, 0, jobFailed)
	assert.Nil(s.T(), j)
	assert.Contains(s.T(), err.Error(), ErrParentJobFailed.Error())

	j, err = w.ValidateJob(ctx, 0, validJob)
	assert.NoError(s.T(), err)
	assert.EqualValues(s.T(), validJobId, j.ID)

	j, err = w.ValidateJob(ctx, 1, validJob)
	assert.Nil(s.T(), j)
	assert.Contains(s.T(), err.Error(), ErrQueJobProcessed.Error())

	j, err = w.ValidateJob(ctx, 2, validJob)
	assert.Nil(s.T(), j)
	assert.Contains(s.T(), err.Error(), "could not retrieve job key from database, err: some db error")

	w.cfg = service.Config{ACOConfigs: []service.ACOConfig{}}
	j, err = w.ValidateJob(ctx, 2, validJob)
	assert.Nil(s.T(), j)
	assert.Contains(s.T(), err.Error(), ErrNoACOConfigs.Error())
}

func (s *WorkerTestSuite) TestCreateJobKeys() {
	repo := &repository.MockRepository{}
	repo.On("CreateJobKeys", testUtils.CtxMatcher, mock.Anything).Return(nil)
	repo.On("GetJobByID", testUtils.CtxMatcher, uint(1)).Return(&models.Job{Status: models.JobStatusCompleted}, nil)

	keys := []models.JobKey{
		{JobID: 1, FileName: models.BlankFileName, ResourceType: "Patient"},
		{JobID: 1, FileName: uuid.New() + ".ndjson", ResourceType: "Coverage"},
	}

	err := createJobKeys(s.logctx, repo, keys)
	assert.NoError(s.T(), err)
}

func (s *WorkerTestSuite) TestCreateJobKeys_CreateJobKeysError() {
	r := &repository.MockRepository{}

	keys := []models.JobKey{
		{JobID: 1, FileName: models.BlankFileName, ResourceType: "Patient"},
		{JobID: 1, FileName: uuid.New() + ".ndjson", ResourceType: "Coverage"},
	}

	r.On("CreateJobKeys", testUtils.CtxMatcher, mock.Anything).Return(fmt.Errorf("some db error"))
	err := createJobKeys(s.logctx, r, keys)
	assert.ErrorContains(s.T(), err, "error creating job key records for filenames")
	assert.ErrorContains(s.T(), err, keys[0].FileName)
	assert.ErrorContains(s.T(), err, keys[1].FileName)
	assert.ErrorContains(s.T(), err, "some db error")
}

func (s *WorkerTestSuite) TestFhirBundleToResourceNDJSON() {
	ctx := context.Background()
	fileUUID := uuid.New()
	f, err := os.CreateTemp("./", fmt.Sprintf("%s.ndjson", fileUUID))
	assert.Nil(s.T(), err)
	defer f.Close()
	w := bufio.NewWriter(f)
	defer w.Flush()
	entries := []fhir.BundleEntry{
		{
			"resource": map[string]string{"test": "entry"},
		}, {
			"resource": map[string]string{"test2": "entry2"},
		}, {
			"invalid": "entry",
		},
	}
	b := fhir.Bundle{Entries: entries}
	beneID := "MBITEST"
	acoID := "A9994"

	hasEntries := fhirBundleToResourceNDJSON(ctx, w, &b, "ExplanationOfBenefit", beneID, acoID, fileUUID, "./")
	assert.True(s.T(), hasEntries)

	_, err = f.Seek(0, io.SeekStart)
	assert.Nil(s.T(), err)
	data, err := io.ReadAll(f)
	assert.Nil(s.T(), err)
	assert.Equal(s.T(), "{\"test\":\"entry\"}\n{\"test2\":\"entry2\"}\n", string(data))
}

func (s *WorkerTestSuite) TestFhirBundleToResourceNDJSON_NoEntries() {
	ctx := context.Background()
	fileUUID := uuid.New()
	f, err := os.CreateTemp("./", fmt.Sprintf("%s.ndjson", fileUUID))
	assert.Nil(s.T(), err)
	defer f.Close()
	w := bufio.NewWriter(f)
	defer w.Flush()
	entries := []fhir.BundleEntry{
		{
			"invalid": "entry",
		},
	}
	b := fhir.Bundle{Entries: entries}
	beneID := "MBITEST"
	acoID := "A9994"

	hasEntries := fhirBundleToResourceNDJSON(ctx, w, &b, "ExplanationOfBenefit", beneID, acoID, fileUUID, "./")
	assert.False(s.T(), hasEntries)

	_, err = f.Seek(0, io.SeekStart)
	assert.Nil(s.T(), err)
	data, err := io.ReadAll(f)
	assert.Nil(s.T(), err)
	assert.Equal(s.T(), "", string(data))
}

func generateUniqueJobID(t *testing.T, db *sql.DB, acoID uuid.UUID) int {
	j := models.Job{
		ACOID:      acoID,
		RequestURL: "/some/request/URL",
	}
	postgrestest.CreateJobs(t, db, &j)
	id, _ := safecast.ToInt(j.ID)
	return id
}

// first argument is earliest, second argument is latest
func claimsWindowMatcher(times ...time.Time) (matcher interface{}) {
	expected := client.ClaimsWindow{}
	switch len(times) {
	case 2:
		expected.Latest = times[1]
		fallthrough
	case 1:
		expected.Earliest = times[0]
	}

	return mock.MatchedBy(func(actual client.ClaimsWindow) bool {
		return expected.Earliest.Equal(actual.Earliest) &&
			expected.Latest.Equal(actual.Latest)
	})
}

func assertEqualErrorFiles(t *testing.T, expected, actual string) {
	// Since we have multiple OperationOutcome responses to handle
	// we need to split them and deserialize them individually.
	// By placing them in a map[string]interface{} we can ensure equality
	// even if the order of the JSON fields are different.
	var expectedOO, actualOO []map[string]interface{}
	for _, part := range strings.Split(expected, "\n") {
		var obj map[string]interface{}
		fmt.Println(part)
		assert.NoError(t, json.Unmarshal([]byte(part), &obj))
		expectedOO = append(expectedOO, obj)
	}

	for _, part := range strings.Split(actual, "\n") {
		var obj map[string]interface{}
		assert.NoError(t, json.Unmarshal([]byte(part), &obj))
		actualOO = append(actualOO, obj)
	}

	assert.Equal(t, expectedOO, actualOO)
}

// cryptoRandInt64 generates a cryptographically secure random int64.
func cryptoRandInt64() (int64, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(math.MaxInt64))
	if err != nil {
		return 0, err
	}
	return n.Int64(), nil
}

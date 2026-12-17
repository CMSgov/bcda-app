package worker

import (
	"bufio"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"

	"github.com/CMSgov/bcda-app/bcda/client"
	bcdaErrs "github.com/CMSgov/bcda-app/bcda/errors"
	"github.com/CMSgov/bcda-app/bcda/fhir"
	"github.com/CMSgov/bcda-app/bcda/fhir/stu3"
	"github.com/CMSgov/bcda-app/bcda/models"
	"github.com/CMSgov/bcda-app/bcda/responseutils"
	"github.com/CMSgov/bcda-app/bcda/service"
	"github.com/CMSgov/bcda-app/bcda/utils"
	"github.com/CMSgov/bcda-app/bcdaworker/queueing/worker_types"
	"github.com/CMSgov/bcda-app/bcdaworker/repository"
	"github.com/CMSgov/bcda-app/bcdaworker/repository/postgres"
	"github.com/CMSgov/bcda-app/conf"
	"github.com/CMSgov/bcda-app/log"
	"github.com/ccoveille/go-safecast"
	"github.com/sirupsen/logrus"

	"github.com/pborman/uuid"
)

type Worker interface {
	ValidateJob(ctx context.Context, queJobID int64, jobArgs worker_types.JobEnqueueArgs) (*models.Job, error)
	ProcessJob(ctx context.Context, queJobID int64, job models.Job, jobArgs worker_types.JobEnqueueArgs) error
}

type worker struct {
	r   repository.Repository
	cfg service.Config
}

func NewWorker(db *sql.DB, cfg service.Config) *worker {
	return &worker{r: postgres.NewRepository(db), cfg: cfg}
}

func (w *worker) ValidateJob(ctx context.Context, qjobID int64, jobArgs worker_types.JobEnqueueArgs) (*models.Job, error) {
	if len(w.cfg.ACOConfigs) == 0 {
		return nil, ErrNoACOConfigs
	}

	if len(jobArgs.BBBasePath) == 0 {
		return nil, ErrNoBasePathSet
	}

	jobID, err := safecast.ToUint(jobArgs.ID)
	if err != nil {
		return nil, err
	}

	exportJob, err := w.r.GetJobByID(ctx, jobID)
	if errors.Is(err, repository.ErrJobNotFound) {
		return nil, ErrParentJobNotFound
	} else if err != nil {
		return nil, fmt.Errorf("could not retrieve job from database, err: %w", err)
	}

	if exportJob.Status == models.JobStatusCancelled {
		return nil, ErrParentJobCancelled
	}

	if exportJob.Status == models.JobStatusFailed {
		return nil, ErrParentJobFailed
	}

	_, err = w.r.GetJobKey(ctx, jobID, qjobID)
	if errors.Is(err, repository.ErrJobKeyNotFound) {
		// No job key exists, which means this queue job needs to be processed.
		return exportJob, nil
	} else if err != nil {
		return nil, fmt.Errorf("could not retrieve job key from database, err: %w", err)
	} else {
		// If there was no error, we found a job key and can avoid re-processing the job.
		return nil, ErrQueJobProcessed
	}
}

func (w *worker) ProcessJob(ctx context.Context, queJobID int64, job models.Job, jobArgs worker_types.JobEnqueueArgs) error {
	aco, err := w.r.GetACOByUUID(ctx, job.ACOID)
	if err != nil {
		return fmt.Errorf("processJob: could not retrieve ACO from database by UUID %s, err: %w", job.ACOID, err)
	}

	ctx, _ = log.SetLoggerFields(ctx, logrus.Fields{"cms_id": aco.CMSID})
	err = w.r.UpdateJobStatusCheckStatus(ctx, job.ID, models.JobStatusPending, models.JobStatusInProgress)
	if err != nil && !errors.Is(err, repository.ErrJobNotUpdated) {
		return fmt.Errorf("processJob: could not update job status in database, err: %w", err)
	}

	// EOB FLOW Step 2
	// Creates a fresh BlueButtonClient on every subjob invocation.
	//
	// NEEDS IMPROVEMENT
	// NewBlueButtonClient reloads TLS certs/CA PEMs from disk and allocates a new http.Transport
	// with IdleConnTimeout=0 (unlimited) and never calls CloseIdleConnections() on return.
	// HOW TO FIX: Construct shared BlueButtonClient instances per BFD version once on JobWorker
	// (like PrepareJobWorker) and configure an explicit IdleConnTimeout (90s) on http.Transport.
	bb, err := client.NewBlueButtonClient(client.NewConfig(jobArgs.BBBasePath))
	if err != nil {
		return fmt.Errorf("processJob: could not create Blue Button client, err: %w", err)
	}

	jobID := strconv.Itoa(jobArgs.ID)
	var tempJobPath, stagingPath, payloadPath string
	var payloadDirPerm os.FileMode = 0744
	//temp Job path is not dependent upon the directory. Using a UUID for a directory string prevents race conditions.
	tempJobPath = fmt.Sprintf("%s/%s", conf.GetEnv("FHIR_TEMP_DIR"), uuid.NewRandom())
	if w.cfg.IsSharedExportModel(jobArgs.CMSID) {
		stagingPath = fmt.Sprintf("%s/%s", conf.GetEnv("SHARED_EXPORT_STAGING_DIR"), jobID)
		payloadPath = fmt.Sprintf("%s/%s/%s", conf.GetEnv("SHARED_EXPORT_DIR"), jobArgs.RequestingSystem, jobID)
		// S3 Files consumers mount the shared bucket read-only with non-root UIDs and need 0755 to traverse <RequestingSystem>/<jobID>.
		payloadDirPerm = 0755
	} else {
		stagingPath = fmt.Sprintf("%s/%s", conf.GetEnv("FHIR_STAGING_DIR"), jobID)
		payloadPath = fmt.Sprintf("%s/%s", conf.GetEnv("FHIR_PAYLOAD_DIR"), jobID)
	}

	// EOB FLOW Step 3
	// Writes uncompressed NDJSON to local container ephemeral storage (FHIR_TEMP_DIR/<uuid>)
	// before compressing to FHIR_STAGING_DIR (EFS or S3 Files).
	// Note: SIGKILL skips defer os.RemoveAll(tempJobPath); orphaned files in
	// FHIR_TEMP_DIR are only cleared on worker restart (clearTempDirectory in bcdaworker/cli/cli.go).
	// Create a temporary path for the job files before they go into the staging directory
	if err = utils.CreateDir(tempJobPath); err != nil {
		return fmt.Errorf("processJob: could not create temporary directory on worker for jobID %s, err: %w", jobID, err)
	}
	defer os.RemoveAll(tempJobPath)

	if err = utils.CreateDir(stagingPath); err != nil {
		return fmt.Errorf("processJob: could not create FHIR staging path directory for jobID %s, err: %w", jobID, err)
	}

	// Create directory for job results.
	// This will be used in the clean up later to move over processed files.
	if err = utils.CreateDirWithPerm(payloadPath, payloadDirPerm); err != nil {
		return fmt.Errorf("processJob: could not create FHIR payload path directory, err: %w", err)
	}

	jobKeys, err := writeBBDataToFile(ctx, w.r, bb, *aco.CMSID, queJobID, jobArgs, tempJobPath, w.cfg)
	if err != nil {
		return fmt.Errorf("processJob: Error occurred when writing BFD Data to file, err: %w", err)
	}

	//move the files over
	err = compressFiles(ctx, tempJobPath, stagingPath)
	if err != nil {
		return err
	}

	err = createJobKeys(ctx, w.r, jobKeys)
	if err != nil {
		return err
	}

	_, err = CheckJobCompleteAndCleanup(ctx, w.r, job.ID, stagingPath, payloadPath)
	if err != nil {
		return fmt.Errorf("error checking job completion & cleanup for job id %d, err: %w", job.ID, err)
	}

	return nil
}

func compressFiles(ctx context.Context, tempDir string, stagingDir string) error {
	logger := log.GetCtxLogger(ctx)
	// Open the input file
	files, err := os.ReadDir(tempDir)
	if err != nil {
		err = fmt.Errorf("error reading from the staging directory for files for Job, err: %w", err)
		return err
	}
	gzipLevel, err := strconv.Atoi(os.Getenv("COMPRESSION_LEVEL"))
	if err != nil || gzipLevel < 1 || gzipLevel > 9 { //levels 1-9 supported by BCDA.
		gzipLevel = gzip.DefaultCompression
		logger.Warnf("COMPRESSION_LEVEL not set to appropriate value; using default.")
	}
	for _, f := range files {
		oldPath := fmt.Sprintf("%s/%s", tempDir, f.Name())
		newPath := fmt.Sprintf("%s/%s", stagingDir, f.Name())
		//Anonymous function to ensure defer statements run
		err := func() error {
			inputFile, err := os.Open(filepath.Clean(oldPath))
			if err != nil {
				return err
			}
			defer CloseOrLogError(logger, inputFile)

			outputFile, err := os.Create(filepath.Clean(newPath))
			if err != nil {
				return err
			}
			defer CloseOrLogError(logger, outputFile)
			gzipWriter, err := gzip.NewWriterLevel(outputFile, gzipLevel)
			if err != nil {
				return err
			}
			defer gzipWriter.Close()

			// EOB FLOW Step 11
			// Streams uncompressed NDJSON from FHIR_TEMP_DIR into FHIR_STAGING_DIR (EFS / S3 Files).
			// Optional cleanup: single-pass gzip in writeBBDataToFile avoids this second disk pass.
			// Copy the data from the input file to the gzip writer
			if _, err := io.Copy(gzipWriter, inputFile); err != nil {
				return err
			}
			return nil
		}()
		if err != nil {
			return err
		}

	}
	return nil

}

func CloseOrLogError(logger logrus.FieldLogger, f *os.File) {
	if f == nil {
		return
	}
	if err := f.Close(); err != nil {
		logger.Warnf("Error closing file: %v", err)
	}
}

// writeBBDataToFile sends requests to BlueButton and writes the results to ndjson files.
// A list of JobKeys are returned, containing the names of files that were created.
// Filesnames can be "blank.ndjson", "<uuid>.ndjson", or "<uuid>-error.ndjson".
func writeBBDataToFile(
	ctx context.Context,
	r repository.Repository,
	bb client.APIClient,
	cmsID string,
	queJobID int64,
	jobArgs worker_types.JobEnqueueArgs,
	tmpDir string,
	cfg service.Config,
) (jobKeys []models.JobKey, err error) {

	id, err := safecast.ToUint(jobArgs.ID)
	if err != nil {
		return nil, err
	}
	jobKeys = append(jobKeys, models.JobKey{JobID: id, QueJobID: &queJobID, FileName: models.BlankFileName, ResourceType: jobArgs.ResourceType})

	logger := log.GetCtxLogger(ctx)

	var bundleFunc func(bene models.CCLFBeneficiary) (*fhir.Bundle, error)
	// NOTE: Currently all Coverage/EOB/Patient requests are for adjudicated data and
	// Claim/ClaimResponse are partially-adjudicated, future work may require checking what
	// kind of backing data to pull from if there is overlap (one or more FHIR resource
	// used for representing both adjudicated and partially-adjudicated data)
	switch jobArgs.ResourceType {
	case "Coverage":
		bundleFunc = func(bene models.CCLFBeneficiary) (*fhir.Bundle, error) {
			return bb.GetCoverage(jobArgs, bene.BlueButtonID)
		}
	case "ExplanationOfBenefit":
		bundleFunc = func(bene models.CCLFBeneficiary) (*fhir.Bundle, error) {
			cw := client.ClaimsWindow{
				Earliest: jobArgs.ClaimsWindow.Earliest,
				Latest:   jobArgs.ClaimsWindow.Latest}
			return bb.GetExplanationOfBenefit(jobArgs, bene.BlueButtonID, cw)
		}
	case "Patient":
		bundleFunc = func(bene models.CCLFBeneficiary) (*fhir.Bundle, error) {
			return bb.GetPatient(jobArgs, bene.BlueButtonID)
		}
		//NOTE: The assumption is Claim/ClaimResponse is always partially-adjudicated, future work may require checking what
		//kind of backing data to pull from
	case "Claim":
		bundleFunc = func(bene models.CCLFBeneficiary) (*fhir.Bundle, error) {
			cw := client.ClaimsWindow{
				Earliest: jobArgs.ClaimsWindow.Earliest,
				Latest:   jobArgs.ClaimsWindow.Latest}
			return bb.GetClaim(jobArgs, bene.MBI, cw)
		}
	case "ClaimResponse":
		bundleFunc = func(bene models.CCLFBeneficiary) (*fhir.Bundle, error) {
			cw := client.ClaimsWindow{
				Earliest: jobArgs.ClaimsWindow.Earliest,
				Latest:   jobArgs.ClaimsWindow.Latest}
			return bb.GetClaimResponse(jobArgs, bene.MBI, cw)
		}
	default:
		return jobKeys, fmt.Errorf("unsupported resource type requested: %s", jobArgs.ResourceType)
	}

	fileUUID := uuid.New()
	f, err := os.Create(fmt.Sprintf("%s/%s.ndjson", tmpDir, fileUUID))
	if err != nil {
		return jobKeys, fmt.Errorf("error creating ndjson file, err: %w", err)
	}

	defer utils.CloseFileAndLogError(f)

	w := bufio.NewWriter(f)
	defer w.Flush()

	errorCount := 0          // count of bene requests that had some unexpected error when retrieving data from BFD (ie 4xx/5xx error)
	benesRetrievedCount := 0 // count of benes that were successfully retrieved from BFD (does not include benes that were not found nor request 4xx/5xx errors)
	benesWithDataCount := 0  // count of benes that had at least one resource returned from BFD (ie not an empty bundle)
	totalBeneIDs := float64(len(jobArgs.BeneficiaryIDs))

	// EOB FLOW Step 4
	// Processes BeneficiaryIDs sequentially (batched at BCDA_FHIR_MAX_RECORDS_EOB=50).
	for _, beneID := range jobArgs.BeneficiaryIDs {
		// NEEDS IMPROVEMENT (Ticket 9905):
		// Checking ctx.Err() == context.Canceled ignores context.DeadlineExceeded when
		// JobWorker.Timeout() fires, so the loop continues executing and allocating after timeout.
		// Additionally, ctx is not passed into bb.GetExplanationOfBenefit / tryBundleRequest.
		// HOW TO FIX: Check ctx.Err() != nil and propagate ctx into BlueButtonClient HTTP requests
		// and retry backoff.
		// if the parent job was cancelled, stop processing beneIDs and fail the job
		if ctx.Err() == context.Canceled {
			return jobKeys, fmt.Errorf("job cancelled, err: %w", ctx.Err())
		}

		fileErrMsg, code, err := func() (string, stu3.IssueTypeCode, error) {
			// NOTE: with adjudicated data sets, we first need to lookup the Patient ID
			// before gathering EOB/Coverage results; however with partially-adjudicated data
			// that is not yet possible because their are no Patient FHIR resources. This
			// boolean indicates whether or not we need to skip that lookup step
			fetchBBId := !utils.ContainsString([]string{"Claim", "ClaimResponse"}, jobArgs.ResourceType)

			bene := models.CCLFBeneficiary{}
			// This logic fork is between shared endpoint and normal job processing.  The only difference
			// is how we set/retrieve/update the beneficiary that we then use to send a request to BFD for.
			if cfg.IsSharedExportModel(jobArgs.CMSID) {
				bene.MBI = beneID
				bbID, err := getBlueButtonID(bb, beneID, jobArgs)
				if err != nil {
					//MBI is appended inside file, not printed out to system logs
					return fmt.Sprintf("Error retrieving BlueButton ID for cclfBeneficiary MBI %s", beneID), stu3.IssueTypeCodeNotFound, err
				}
				bene.BlueButtonID = bbID
			} else { // normal job handling
				id, err := strconv.ParseUint(beneID, 10, 64)
				if err != nil {
					return fmt.Sprintf("Error failed to convert %s to uint", beneID), stu3.IssueTypeCodeException, err
				}

				bene, err = getBeneficiary(ctx, r, uint(id), bb, fetchBBId, jobArgs)
				if err != nil {
					//MBI is appended inside file, not printed out to system logs
					return fmt.Sprintf("Error retrieving BlueButton ID for cclfBeneficiary MBI %s", bene.MBI), stu3.IssueTypeCodeNotFound, err
				}
			}

			b, err := bundleFunc(bene)
			if err != nil {
				//MBI is appended inside file, not printed out to system logs
				return fmt.Sprintf("Error retrieving %s for beneficiary MBI %s in ACO %s", jobArgs.ResourceType, bene.MBI, jobArgs.ACOID), stu3.IssueTypeCodeNotFound, err
			}
			hadData := fhirBundleToResourceNDJSON(ctx, w, b, jobArgs.ResourceType, beneID, cmsID, fileUUID, tmpDir)
			if hadData {
				benesWithDataCount++
			}

			return "", stu3.IssueTypeCode(""), nil
		}()

		if err != nil {
			if reqErr, ok := errors.AsType[*bcdaErrs.RequestedBeneficiaryNotFoundError](err); ok {
				logger.Warn(reqErr)
			} else {
				errorCount++
				logger.Error(err)
			}
			appendErrorToFile(ctx, fileUUID, code, responseutils.BbErr, fileErrMsg, tmpDir)
		} else {
			benesRetrievedCount++
		}
	}

	failPct := (float64(errorCount) / totalBeneIDs) * 100
	benesRetrievedPercent := int(math.Round((float64(benesRetrievedCount) / totalBeneIDs) * 100))
	logger.Infof("Job Failure: %.2f%%, benesRetrieved %%: %v, benesWithData: %v", failPct, benesRetrievedPercent, benesWithDataCount)

	if err = w.Flush(); err != nil {
		return jobKeys, fmt.Errorf("error in writing the buffered data to the writer, err: %w", err)
	}

	fstat, err := f.Stat()
	if err != nil {
		return jobKeys, fmt.Errorf("error in obtaining FileInfo structure describing the file for ndjson fileUUID %s jobId %d for cmsID %s, err: %w", fileUUID, jobArgs.ID, cmsID, err)
	}

	pr := &jobKeys[0]
	if fstat.Size() != 0 {
		(*pr).FileName = fileUUID + ".ndjson"
	}

	(*pr).BenesRetrievedPercent = benesRetrievedPercent
	(*pr).BenesWithData = benesWithDataCount

	// we create/append OpOutcomes into an error file whenever we either dont find data in BFD or there was some other error
	// we compare total benes for the subjob to benesRetrievedCount as the latter accounts for both above situations.
	// we need to then make sure that we are creating a job key for that error file to make sure that clients can download that file later on.
	if benesRetrievedCount < len(jobArgs.BeneficiaryIDs) {
		jobKeys = append(jobKeys, models.JobKey{JobID: id, QueJobID: &queJobID, FileName: fileUUID + "-error.ndjson", ResourceType: jobArgs.ResourceType})
	}
	return jobKeys, nil
}

// getBeneficiary returns the beneficiary. The bb ID value is retrieved and set in the model.
func getBeneficiary(ctx context.Context, r repository.Repository, beneID uint, bb client.APIClient, fetchBBId bool, jobData worker_types.JobEnqueueArgs) (models.CCLFBeneficiary, error) {
	bene, err := r.GetCCLFBeneficiaryByID(ctx, beneID)
	if err != nil {
		return models.CCLFBeneficiary{}, fmt.Errorf("error retrieving cclfBeneficiary record by cclfBeneficiaryId %d, err: %w", beneID, err)
	}

	cclfBeneficiary := *bene

	if fetchBBId {
		bbID, err := getBlueButtonID(bb, cclfBeneficiary.MBI, jobData)
		if err != nil {
			return cclfBeneficiary, err
		}

		if cclfBeneficiary.BlueButtonID != bbID {
			err = r.UpdateCCLFBeneficiaryBlueButtonID(ctx, beneID, bbID)
			if err != nil {
				log.GetCtxLogger(ctx).Warnf("failed to update blueButtonId in DB for cclfBeneficiaryId %d: %s", beneID, err.Error())
			}
			cclfBeneficiary.BlueButtonID = bbID
		}
	}

	return cclfBeneficiary, nil
}

func appendErrorToFile(ctx context.Context, fileUUID string,
	code stu3.IssueTypeCode,
	detailsCode, detailsDisplay string, tempDir string) {

	logger := log.GetCtxLogger(ctx)
	rw := responseutils.NewFhirResponseWriter()
	oo := rw.CreateOpOutcome(stu3.IssueSeverityError, code, detailsCode, detailsDisplay)

	fileName := fmt.Sprintf("%s/%s-error.ndjson", tempDir, fileUUID)
	/* #nosec -- opening file defined by variable */
	f, err := os.OpenFile(fileName, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)

	if err != nil {
		err = fmt.Errorf("unable to append error to file: OS error encountered while opening the file, err: %w", err)
		logger.Error(err)
		return
	}

	defer utils.CloseFileAndLogError(f)
	if _, err := rw.WriteOperationOutcome(f, oo); err != nil {
		err = fmt.Errorf("issue during append error to file: Error encountered during WriteOperationalOutcome, err: %w", err)
		logger.Error(err)
	}

	// Separate any subsequent error entries
	if _, err := f.WriteString("\n"); err != nil {
		err = fmt.Errorf("issue during append error to file: Unable to write new line separator, err: %w", err)
		logger.Error(err)
	}
}

// EOB FLOW Step 10
//
// NEEDS IMPROVEMENT (PRIMARY CPU & ALLOCATION BOTTLENECK):
// Never inspects or mutates fields inside entry["resource"], yet calls json.Marshal on the
// expanded map[string]interface{} tree.
// HOW TO FIX:
//   - Option 1 (Recommended first step): Keep entry.Resource as raw JSON (json.RawMessage),
//     run json.Compact on a reused buffer to strip whitespace/newlines, and write it with '\n'.
//   - Option 2 (Direct streaming): Decode one entry at a time via json.NewDecoder(resp.Body),
//     compact with json.Compact, and write immediately to w (eliminates full-bundle retention;
//     HTTP retry rollback must flush w, Seek/Truncate the file, and call w.Reset(f)).
func fhirBundleToResourceNDJSON(ctx context.Context, w *bufio.Writer, b *fhir.Bundle, jsonType, beneficiaryID, acoID, fileUUID string, tmpDir string) (hadData bool) {
	defer w.Flush()
	logger := log.GetCtxLogger(ctx)
	hasAtLeastOneEntry := false

	for _, entry := range b.Entries {
		if entry["resource"] == nil {
			continue
		}
		hasAtLeastOneEntry = true

		entryJSON, err := json.Marshal(entry["resource"])
		// This is unlikely to happen because we just unmarshalled this data a few lines above.
		if err != nil {
			logger.Error(err)
			appendErrorToFile(ctx, fileUUID, stu3.IssueTypeCodeException,
				responseutils.InternalErr, fmt.Sprintf("Error marshaling %s to JSON for beneficiary %s in ACO %s", jsonType, beneficiaryID, acoID), tmpDir)
			continue
		}

		_, err = w.Write(append(entryJSON, '\n'))
		if err != nil {
			logger.Error(err)
			appendErrorToFile(ctx, fileUUID, stu3.IssueTypeCodeException,
				responseutils.InternalErr, fmt.Sprintf("Error writing %s to file for beneficiary %s in ACO %s", jsonType, beneficiaryID, acoID), tmpDir)
		}
	}

	return hasAtLeastOneEntry
}

func CheckJobCompleteAndCleanup(ctx context.Context, r repository.Repository, jobID uint, stagingPath, payloadPath string) (jobCompleted bool, err error) {
	logger := log.GetCtxLogger(ctx)
	j, err := r.GetJobByID(ctx, jobID)
	if err != nil {
		return false, fmt.Errorf("failed retrieve job by id (Job %d), err: %w", jobID, err)
	}

	switch j.Status {
	case models.JobStatusCompleted:
		return true, nil
	case models.JobStatusCancelled, models.JobStatusFailed:
		// don't update job, Cancelled and Failed are terminal statuses
		logger.Warnf("Failed to mark job as completed (Job %s)", j.Status)
		return true, nil
	}

	completedCount, err := r.GetJobKeyCount(ctx, jobID)
	if err != nil {
		return false, fmt.Errorf("failed get job key count (Job %d), err: %w", jobID, err)
	}

	logger.Debugf("completedCount: %d jobCount: %d", completedCount, j.JobCount)

	// EOB FLOW Step 12 (Job Completion Check):
	// Parent job only transitions to Completed once completedCount >= j.JobCount.
	// See Step 1 note: discarded river_job subjobs never write a job_key, leaving parent jobs
	// stuck "In Progress" unless handled on final attempt failure.
	if completedCount >= j.JobCount {
		files, err := os.ReadDir(stagingPath)
		if err != nil {
			return false, fmt.Errorf("error reading from the staging directory for files for Job %d, err: %w", jobID, err)
		}

		for _, f := range files {
			oldPath := fmt.Sprintf("%s/%s", stagingPath, f.Name())
			newPath := fmt.Sprintf("%s/%s", payloadPath, f.Name())
			err := os.Rename(oldPath, newPath)
			if err != nil {
				return false, fmt.Errorf("error moving the file %s from staging to payload directory, err: %w", f.Name(), err)
			}
		}

		if err = os.Remove(stagingPath); err != nil {
			return false, fmt.Errorf("error removing the staging directory, err: %w", err)
		}

		err = r.UpdateJobStatus(ctx, j.ID, models.JobStatusCompleted)
		if err != nil {
			return false, fmt.Errorf("error updating the job status to %s for job id %d, err: %w", models.JobStatusCompleted, j.ID, err)
		}
		// Able to mark job as completed
		return true, nil

	}
	// We still have parts of the job that are not complete
	return false, nil
}

func createJobKeys(ctx context.Context, r repository.Repository, jobKeys []models.JobKey) error {
	if err := r.CreateJobKeys(ctx, jobKeys); err != nil {
		filenames := ""
		for _, jobKey := range jobKeys {
			filenames += " " + jobKey.FileName
		}
		return fmt.Errorf("error creating job key records for filenames%s, err: %w", filenames, err)
	}

	return nil
}

type JobError struct {
	ErrorString string
}

func (je JobError) Error() string {
	return je.ErrorString
}

var (
	ErrNoBasePathSet      = JobError{"empty BBBasePath: Must be set"}
	ErrParentJobNotFound  = JobError{"parent job not found"}
	ErrParentJobCancelled = JobError{"parent job cancelled"}
	ErrParentJobFailed    = JobError{"parent job failed"}
	ErrQueJobProcessed    = JobError{"que job already processed"}
	ErrNoACOConfigs       = JobError{"no ACO configs found"}
)

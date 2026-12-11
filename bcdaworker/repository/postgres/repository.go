package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/CMSgov/bcda-app/bcda/constants"
	"github.com/CMSgov/bcda-app/bcda/models"
	"github.com/CMSgov/bcda-app/bcdaworker/repository"
	"github.com/huandu/go-sqlbuilder"
	"github.com/pborman/uuid"
)

type queryable interface {
	QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row
}

type executable interface {
	ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error)
}

const (
	sqlFlavor = sqlbuilder.PostgreSQL
)

// Ensure Repository satisfies the interface
var _ repository.Repository = &Repository{}

type Repository struct {
	queryable
	executable
}

func NewRepository(db *sql.DB) *Repository {
	return &Repository{db, db}
}

func NewRepositoryTx(tx *sql.Tx) *Repository {
	return &Repository{tx, tx}
}

func (r *Repository) GetACOByUUID(ctx context.Context, uuid uuid.UUID) (*models.ACO, error) {
	sb := sqlFlavor.NewSelectBuilder().Select("id", "uuid", "cms_id", "name").From("acos")
	sb.Where(sb.Equal("uuid", uuid))

	query, args := sb.Build()
	row := r.QueryRowContext(ctx, query, args...)
	var (
		aco         models.ACO
		name, cmsID sql.NullString
	)
	err := row.Scan(&aco.ID, &aco.UUID, &cmsID, &name)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("no ACO record found for uuid %s", uuid)
		}
		return nil, err
	}
	aco.Name, aco.CMSID = name.String, &cmsID.String
	return &aco, nil
}

func (r *Repository) GetCCLFBeneficiaryByID(ctx context.Context, id uint) (*models.CCLFBeneficiary, error) {
	sb := sqlFlavor.NewSelectBuilder()
	sb.Select("id", "file_id", "mbi", "blue_button_id")
	sb.From("cclf_beneficiaries").Where(sb.Equal("id", id))

	query, args := sb.Build()
	row := r.QueryRowContext(ctx, query, args...)

	var (
		bene models.CCLFBeneficiary
		bbID sql.NullString
	)

	if err := row.Scan(&bene.ID, &bene.FileID, &bene.MBI, &bbID); err != nil {
		return nil, err
	}
	bene.BlueButtonID = bbID.String

	return &bene, nil
}

func (r *Repository) UpdateCCLFBeneficiaryBlueButtonID(ctx context.Context, id uint, blueButtonID string) error {
	ub := sqlFlavor.NewUpdateBuilder().Update("cclf_beneficiaries")
	ub.Set(ub.Assign("blue_button_id", blueButtonID))
	ub.SetMore(ub.Assign("updated_at", sqlbuilder.Raw("NOW()")))
	ub.Where(ub.Equal("id", id))

	query, args := ub.Build()
	_, err := r.ExecContext(ctx, query, args...)
	return err
}

func (r *Repository) GetJobByID(ctx context.Context, jobID uint) (*models.Job, error) {
	sb := sqlFlavor.NewSelectBuilder()
	sb.Select("id", "aco_id", "request_url", "status", "transaction_time", "job_count", "created_at", "updated_at", "benes_attributed_to_aco")
	sb.From("jobs").Where(sb.Equal("id", jobID))

	query, args := sb.Build()

	var (
		j                                     models.Job
		transactionTime, createdAt, updatedAt sql.NullTime
	)

	err := r.QueryRowContext(ctx, query, args...).Scan(
		&j.ID,
		&j.ACOID,
		&j.RequestURL,
		&j.Status,
		&transactionTime,
		&j.JobCount,
		&createdAt,
		&updatedAt,
		&j.BenesAttributedToACO,
	)
	j.TransactionTime, j.CreatedAt, j.UpdatedAt = transactionTime.Time, createdAt.Time, updatedAt.Time

	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, repository.ErrJobNotFound
		}
		return nil, err
	}

	return &j, nil
}

func (r *Repository) UpdateJobStatus(ctx context.Context, jobID uint, new models.JobStatus) error {
	return r.updateJob(ctx,
		map[string]interface{}{"id": jobID},
		map[string]interface{}{"status": new})
}

func (r *Repository) UpdateJobStatusCheckStatus(ctx context.Context, jobID uint, current, new models.JobStatus) error {
	return r.updateJob(ctx,
		map[string]interface{}{"id": jobID, "status": current},
		map[string]interface{}{"status": new})
}

func (r *Repository) CreateJobKey(ctx context.Context, jobKey models.JobKey) error {
	ib := sqlFlavor.NewInsertBuilder().InsertInto("job_keys")
	ib.Cols(
		"job_id",
		"que_job_id",
		"file_name",
		"resource_type",
		"benes_with_data",
		"benes_retrieved_percent",
	).Values(
		jobKey.JobID,
		jobKey.QueJobID,
		jobKey.FileName,
		jobKey.ResourceType,
		jobKey.BenesWithData,
		jobKey.BenesRetrievedPercent,
	)

	query, args := ib.Build()
	_, err := r.ExecContext(ctx, query, args...)
	return err
}

func (r *Repository) CreateJobKeys(ctx context.Context, jobKeys []models.JobKey) error {
	ib := sqlFlavor.NewInsertBuilder().InsertInto("job_keys")
	ib.Cols(
		"job_id",
		"que_job_id",
		"file_name",
		"resource_type",
		"benes_with_data",
		"benes_retrieved_percent",
	)

	for _, jobKey := range jobKeys {
		ib.Values(
			jobKey.JobID,
			jobKey.QueJobID,
			jobKey.FileName,
			jobKey.ResourceType,
			jobKey.BenesWithData,
			jobKey.BenesRetrievedPercent,
		)
	}

	query, args := ib.Build()

	_, err := r.ExecContext(ctx, query, args...)
	return err
}

func (r *Repository) GetJobKeyCount(ctx context.Context, jobID uint) (int, int, error) {
	sb := sqlFlavor.NewSelectBuilder().Select(fmt.Sprintf("COUNT(1), COUNT(CASE WHEN file_name LIKE '%%%s%%' THEN 1 END)", constants.SubJobFailureFileName)).From("job_keys")
	sb.Where(sb.Equal("job_id", jobID))
	// Ignore error files and the warnings-and-info file from completed count.
	sb.Where(sb.NotLike("file_name", "%-error.ndjson%"), sb.NotEqual("file_name", constants.WarningsAndInfoFileName))

	query, args := sb.Build()
	var totalCount, failedCount int
	if err := r.QueryRowContext(ctx, query, args...).Scan(&totalCount, &failedCount); err != nil {
		return -1, -1, err
	}
	return totalCount, failedCount, nil
}

func (r *Repository) GetJobKey(ctx context.Context, jobID uint, qjobID int64) (*models.JobKey, error) {
	sb := sqlFlavor.NewSelectBuilder().Select(
		"id",
		"file_name",
		"resource_type",
		"benes_with_data",
		"benes_retrieved_percent",
	).From("job_keys")
	sb.Where(sb.And(sb.Equal("job_id", jobID), sb.Equal("que_job_id", qjobID)))

	query, args := sb.Build()
	row := r.QueryRowContext(ctx, query, args...)

	jk := &models.JobKey{JobID: jobID, QueJobID: &qjobID}

	if err := row.Scan(
		&jk.ID,
		&jk.FileName,
		&jk.ResourceType,
		&jk.BenesWithData,
		&jk.BenesRetrievedPercent,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, repository.ErrJobKeyNotFound
		}
		return nil, err
	}

	jk.FileName = strings.TrimSpace(jk.FileName)

	return jk, nil
}

func (r *Repository) UpdateJobKey(ctx context.Context, jobKey models.JobKey) error {
	if jobKey.ID == 0 || jobKey.JobID == 0 || jobKey.QueJobID == nil {
		return errors.New("ID, JobID, and QueJobID must all be set in order to update a job_key")
	}

	ub := sqlFlavor.NewUpdateBuilder().Update("job_keys")
	ub.Set(
		ub.Assign("updated_at", sqlbuilder.Raw("NOW()")),
		ub.Assign("resource_type", jobKey.ResourceType),
		ub.Assign("file_name", jobKey.FileName),
		ub.Assign("benes_with_data", jobKey.BenesWithData),
		ub.Assign("benes_retrieved_percent", jobKey.BenesRetrievedPercent),
	)
	ub.Where(
		ub.Equal("id", jobKey.ID),
		ub.Equal("job_id", jobKey.JobID),
		ub.Equal("que_job_id", *jobKey.QueJobID),
	)

	query, args := ub.Build()
	result, err := r.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}

	if affected == 0 {
		return repository.ErrJobKeyNotUpdated
	}

	return nil
}

func (r *Repository) updateJob(ctx context.Context, clauses map[string]interface{}, fieldAndValues map[string]interface{}) error {
	ub := sqlFlavor.NewUpdateBuilder().Update("jobs")
	ub.Set(ub.Assign("updated_at", sqlbuilder.Raw("NOW()")))
	for field, value := range fieldAndValues {
		ub.SetMore(ub.Assign(field, value))
	}
	for field, value := range clauses {
		ub.Where(ub.Equal(field, value))
	}

	query, args := ub.Build()
	result, err := r.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}

	if affected == 0 {
		return repository.ErrJobNotUpdated
	}

	return nil
}

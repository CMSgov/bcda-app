package errors

import "fmt"

type EntityNotFoundError struct {
	Err   error
	CMSID string
}

func (e *EntityNotFoundError) Error() string {
	return fmt.Sprintf("no aco found for cmsID %s: %s", e.CMSID, e.Err)
}

type RequestorDataError struct {
	Err error
	Msg string
}

func (e *RequestorDataError) Error() string {
	return fmt.Sprintf("Requestor Data Error encountered - %s. Err: %s", e.Msg, e.Err)
}

type InternalParsingError struct {
	Err error
	Msg string
}

func (e *InternalParsingError) Error() string {
	return fmt.Sprintf("Internal Parsing Error encountered - %s. Err: %s", e.Msg, e.Err)
}

type ConfigError struct {
	Err error
	Msg string
}

func (e *ConfigError) Error() string {
	return fmt.Sprintf("Configuration Error encountered - %s. Err: %s", e.Msg, e.Err)
}

type RequestTimeoutError struct {
	Err error
	Msg string
}

func (e *RequestTimeoutError) Error() string {
	return fmt.Sprintf("Request Timeout Error encountered - %s. Err: %s", e.Msg, e.Err)
}

type UnexpectedSSASError struct {
	Err            error
	Msg            string
	SsasStatusCode int
}

func (e *UnexpectedSSASError) Error() string {
	return fmt.Sprintf("Unexpected SSAS Error encountered - %s. Status Code: %v, Err: %s", e.Msg, e.SsasStatusCode, e.Err)
}

type SSASErrorUnauthorized struct {
	Err            error
	Msg            string
	SsasStatusCode int
}

func (e *SSASErrorUnauthorized) Error() string {
	return fmt.Sprintf("Unexpected SSAS Error encountered - %s. Status Code: %v, Err: %s", e.Msg, e.SsasStatusCode, e.Err)
}

type SSASErrorBadRequest struct {
	Err            error
	Msg            string
	SsasStatusCode int
}

func (e *SSASErrorBadRequest) Error() string {
	return fmt.Sprintf("Unexpected SSAS Error encountered - %s. Status Code: %v, Err: %s", e.Msg, e.SsasStatusCode, e.Err)
}

type SSASErrorTooManyRequests struct {
	Err            error
	Msg            string
	SsasStatusCode int
}

func (e *SSASErrorTooManyRequests) Error() string {
	return fmt.Sprintf("Too Many Requests: %s. Status Code: %v, Err: %s", e.Msg, e.SsasStatusCode, e.Err)
}

type ExpiredTokenError struct {
	Err error
	Msg string
}

func (e *ExpiredTokenError) Error() string {
	return fmt.Sprintf("Expired Token Error encountered - %s. Err: %s", e.Msg, e.Err)
}

type InvalidCSVMetadata struct {
	Msg string
}

func (e *InvalidCSVMetadata) Error() string {
	return fmt.Sprintf("CSV Attribution metadata invalid: %s", e.Msg)
}

type AttributionFileAlreadyExists struct {
	Filename string
}

func (e *AttributionFileAlreadyExists) Error() string {
	return fmt.Sprintf("Attribution csv file %s already exists, skipping import...", e.Filename)
}

type InvalidACOConfigError struct {
	CMSID string
}

func (e *InvalidACOConfigError) Error() string {
	return fmt.Sprintf("failed to load or match ACO config (or potentially no ACO Configs set), CMS ID: %+v", e.CMSID)
}

type RequestedBeneficiaryNotFoundError struct {
	Msg string
}

func (e *RequestedBeneficiaryNotFoundError) Error() string {
	return fmt.Sprintf("requested beneficiary not found, err: %s", e.Msg)
}

type UnmarshalError struct {
}

func (e *UnmarshalError) Error() string {
	return "failed to unmarshal data"
}

type BFDRequestError struct {
	Msg string
}

func (e *BFDRequestError) Error() string {
	return fmt.Sprintf("request to BFD failed: %s", e.Msg)
}

type InsertRiverQueueJobError struct {
	JobType string
}

func (e *InsertRiverQueueJobError) Error() string {
	return fmt.Sprintf("failed to insert job of type: %s", e.JobType)
}

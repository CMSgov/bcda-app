package worker

import (
	"encoding/json"
	"strings"

	"github.com/CMSgov/bcda-app/bcda/client"
	"github.com/CMSgov/bcda-app/bcda/constants"
	bcdaErrs "github.com/CMSgov/bcda-app/bcda/errors"
	"github.com/CMSgov/bcda-app/bcda/models"
	"github.com/CMSgov/bcda-app/bcdaworker/queueing/worker_types"
)

// This method will ensure that a valid BlueButton ID is returned.
// If you use cclfBeneficiary.BlueButtonID you will not be guaranteed a valid value
func getBlueButtonID(bb client.APIClient, mbi string, jobData worker_types.JobEnqueueArgs) (blueButtonID string, err error) {
	jsonData, err := bb.GetPatientByMbi(jobData, mbi)
	if err != nil {
		return "", err
	}

	var patient models.Patient
	err = json.Unmarshal([]byte(jsonData), &patient)
	if err != nil {
		return "", &bcdaErrs.UnmarshalError{}
	}

	if len(patient.Entry) == 0 {
		return "", &bcdaErrs.RequestedBeneficiaryNotFoundError{Msg: "patient identifier not found for MBI"}
	}

	var foundIdentifier = false
	var foundBlueButtonID = false
	blueButtonID = patient.Entry[0].Resource.ID
	for _, identifier := range patient.Entry[0].Resource.Identifier {
		if strings.Contains(identifier.System, "us-mbi") {
			if identifier.Value == mbi {
				foundIdentifier = true
				if jobData.BBBasePath == constants.BFDV3Path {
					foundBlueButtonID = true
				}
			}
		} else if strings.Contains(identifier.System, "bene_id") && identifier.Value == blueButtonID {
			foundBlueButtonID = true
		} else if strings.EqualFold(identifier.System, "http://terminology.hl7.org/CodeSystem/v2-0203") {
			// This hot-fix logic to handle the changes made in this PR:
			// https://github.com/CMSgov/beneficiary-fhir-data/pull/474
			// Specifically:
			// https://github.com/CMSgov/beneficiary-fhir-data/pull/474/files#diff-97195cabdd2698fa9148e9ad32fb8fef8dd462a55dabb9eaf4a4b4300f691fddL112
			// https://github.com/CMSgov/beneficiary-fhir-data/pull/474/files#diff-97195cabdd2698fa9148e9ad32fb8fef8dd462a55dabb9eaf4a4b4300f691fddR132
			// https://github.com/CMSgov/beneficiary-fhir-data/pull/474/files#diff-97195cabdd2698fa9148e9ad32fb8fef8dd462a55dabb9eaf4a4b4300f691fddL191
			if identifier.Value == mbi {
				foundIdentifier = true
				foundBlueButtonID = true
			}
		}
	}
	if !foundIdentifier {
		return "", &bcdaErrs.RequestedBeneficiaryNotFoundError{Msg: "identifier not found"}
	}
	if !foundBlueButtonID {
		return "", &bcdaErrs.RequestedBeneficiaryNotFoundError{Msg: "identifier not found in the identifiers"}
	}

	return blueButtonID, nil
}

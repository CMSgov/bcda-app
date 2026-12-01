package smoke

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/CMSgov/bcda-app/bcda/api/request_types"
	"github.com/CMSgov/bcda-app/bcda/auth"
	"github.com/CMSgov/bcda-app/bcda/database"
	"github.com/CMSgov/bcda-app/bcda/utils"
	"github.com/CMSgov/bcda-app/conf"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

// TODO: BCDA-10508
// - need to be able to run this from makefile
// - local configs (env vars, docker env vars, vs test settings, multiple local dbs) need
// to be resolved to add this.
// - these run with vscode go test vars (database_url needs to point to containers) and if local.env has the endpoint enabled

type clientCredentials struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
}

type token struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   string `json:"expires_in"`
	Token_type  string `json:"token_type"`
}

type exportResponse struct {
	TransactionTime     string         `json:"transactionTime"`
	Request             string         `json:"request"`
	RequiresAccessToken bool           `json:"requiresAccessToken"`
	Output              []exportOutput `json:"output"`
	Err                 string         `json:"error"`
	JobID               int            `json:"jobID"`
}

type exportOutput struct {
	ResourceType string `json:"type"`
	URL          string `json:"url"`
}

type SharedBackendSmokeTests struct {
	suite.Suite
	host               string
	sharedAccessACO    clientCredentials
	nonSharedAccessACO clientCredentials
	environment        string
}

// TODO: BCDA-10508 temporary only run in dev and test
func TestSmokeTestsSuite(t *testing.T) {
	environment := utils.FromEnv("DEPLOYMENT_TARGET", "local")
	if environment == "dev" || environment == "test" || environment == "local" {
		suite.Run(t, new(SharedBackendSmokeTests))
	}
}

func (s *SharedBackendSmokeTests) SetupSuite() {
	if s.environment == "local" {
		s.configureLocalTest()
		return
	}

	sci := conf.GetEnv("SHARED_CLIENT_ID")
	require.NotEmpty(s.T(), sci, "SHARED_CLIENT_ID env var not set")
	s.sharedAccessACO.ClientID = sci

	scs := conf.GetEnv("SHARED_CLIENT_SECRET")
	require.NotEmpty(s.T(), scs, "SHARED_CLIENT_SECRET env var not set")
	s.sharedAccessACO.ClientSecret = scs

	nsci := conf.GetEnv("NON_SHARED_CLIENT_ID")
	require.NotEmpty(s.T(), nsci, "NON_SHARED_CLIENT_ID env var not set")
	s.nonSharedAccessACO.ClientID = nsci

	nscs := conf.GetEnv("NON_SHARED_CLIENT_SECRET")
	require.NotEmpty(s.T(), nscs, "NON_SHARED_CLIENT_SECRET env var not set")
	s.nonSharedAccessACO.ClientSecret = nscs

	s.host = conf.GetEnv("API_HOST")
	require.NotEmpty(s.T(), s.host, "API_HOST env var not set")
}

func (s *SharedBackendSmokeTests) TearDownSuite() {}

func (s *SharedBackendSmokeTests) SetupTest() {}

func (s *SharedBackendSmokeTests) TearDownTest() {}

func (s *SharedBackendSmokeTests) TestPostToken() {

	t, err := s.postToken(s.sharedAccessACO.ClientID, s.sharedAccessACO.ClientSecret)
	require.NoError(s.T(), err)
	require.Contains(s.T(), t.Token_type, "bearer")
	require.NotEmpty(s.T(), t.AccessToken)
	require.Equal(s.T(), t.ExpiresIn, "1200")

}

// TODO: (BCDA-10498) remove version checks and add validation for data and resources types
// get synth MBIs from v3 test aco in each environment
func (s *SharedBackendSmokeTests) TestPostSharedExport_SharedPartner() {
	e := request_types.SharedExportPayload{
		SourceQuery: "https://dpc.cms.gov/api/v3/Group/XYZ-ABC/$export",
		System:      "DPC-1",
		TrackingID:  "test-tracking-id",
		Queries: []request_types.SharedExportQuery{
			{
				Headers:       map[string]string{},
				MBIs:          []string{"1S00EU7JJ00", "1S00EU7JJ11", "1S00EU7JJ18", "1S00EU8EX75", "1S00EU8EY44"},
				ResourceTypes: []string{"Patient", "ExplanationOfBenefit", "Coverage"},
				Filters: []request_types.SharedExportFilter{
					{
						Name:  `_since`,
						Value: []byte(`"2026-06-01T08:00:00-05:00"`),
					},
				},
			},
		},
	}

	jsonData, err := json.Marshal(e)
	if err != nil {
		s.T().Fatal(err)
	}
	body := bytes.NewReader(jsonData)

	t, err := s.postToken(s.sharedAccessACO.ClientID, s.sharedAccessACO.ClientSecret)
	require.NoError(s.T(), err)
	require.NotEmpty(s.T(), t)

	j, err := s.postSharedExport(t.AccessToken, body)
	require.NoError(s.T(), err)
	require.Equal(s.T(), http.StatusAccepted, j.StatusCode)
	require.Contains(s.T(), j.Header.Get("Content-Location"), s.host+"/api/v3/jobs")
	job := j.Header.Get("Content-Location")

	var r *http.Response
	var b exportResponse

	r, b, err = s.getJobStatus(t.AccessToken, job)
	require.NoError(s.T(), err)
	require.Contains(s.T(), []int{200, 202}, r.StatusCode, "job failed to complete successfully")

	//TODO: BCDA-10498 - unable to poll for jobs local (BFD request fails) and unable to poll in lower envs
	//poll the status endpoint for ~15 seconds to allow job to be processed
	if s.environment != "local" && r.StatusCode == 202 {
		start := time.Now()
		for time.Since(start) < 15*time.Second {
			r, b, err = s.getJobStatus(t.AccessToken, job)
			require.NoError(s.T(), err)
			if r.StatusCode == 200 {
				break
			}
			time.Sleep(1 * time.Second)
		}
		require.Equal(s.T(), 200, r.StatusCode, "job did not complete within timeframe")
	}
	require.NoError(s.T(), err)
	require.NotEmpty(s.T(), b.Output)
	require.Empty(s.T(), b.Err)

}

func (s *SharedBackendSmokeTests) TestPostSharedExport_NotSharedPartner() {

	t, err := s.postToken(s.nonSharedAccessACO.ClientID, s.nonSharedAccessACO.ClientSecret)
	require.NoError(s.T(), err)
	require.NotEmpty(s.T(), t.AccessToken)

	body := strings.NewReader(`{"since": "2026-08-01T08:00:00-05:00", "version": "v3", "resource_types": ["Patient"], "partner_id": "foo", "data_types": ["adjudicated"], "mbis": ["1234"]}`)
	j, err := s.postSharedExport(t.AccessToken, body)
	require.NoError(s.T(), err)
	require.Equal(s.T(), 401, j.StatusCode, "non shared export partner should not be authorized to use /$shared_export")

}

func (s *SharedBackendSmokeTests) TestPostSharedExport_InvalidBody() {
	e := request_types.SharedExportPayload{
		SourceQuery: "https://dpc.cms.gov/api/v3/Group/XYZ-ABC/$export",
		System:      "DPC-1",
		TrackingID:  "test-tracking-id",
		Queries: []request_types.SharedExportQuery{
			{
				Headers:       map[string]string{},
				MBIs:          []string{"1S00EU7JJ00", "1S00EU7JJ11", "1S00EU7JJ18", "1S00EU8EX75", "1S00EU8EY44"},
				ResourceTypes: []string{"Patient", "ExplanationOfBenefit", "Coverage"},
				Filters:       []request_types.SharedExportFilter{},
			},
		},
	}

	jsonData, err := json.Marshal(e)
	if err != nil {
		s.T().Fatal(err)
	}
	reader := bytes.NewReader(jsonData)
	tests := []struct {
		name       string
		body       io.Reader
		respStatus int
	}{
		{"Start shared export - valid body", reader, http.StatusBadRequest},
		// TODO: add not happy path testing
	}
	t, err := s.postToken(s.sharedAccessACO.ClientID, s.sharedAccessACO.ClientSecret)
	require.NoError(s.T(), err)
	for _, tt := range tests {
		s.Run(tt.name, func() {
			require.NotEmpty(s.T(), t)
			j, err := s.postSharedExport(t.AccessToken, tt.body)
			require.NoError(s.T(), err)
			require.Equal(s.T(), tt.respStatus, j.StatusCode)
			if tt.respStatus == 202 {
				require.Contains(s.T(), j.Header.Get("Content-Location"), "api/v3/jobs")

			}
		})
	}

}

// helper function
func (s *SharedBackendSmokeTests) postToken(client string, secret string) (token, error) {
	httpClient := &http.Client{}
	var t = token{}
	req, _ := http.NewRequest("POST", s.host+"/auth/token", nil)
	req.SetBasicAuth(client, secret)
	req.Header.Add("Accept", "application/json")
	req.Header.Add("User-Agent", "bcda-api-smoke-test")

	resp, err := httpClient.Do(req)
	if err != nil {
		return t, err
	}

	if resp.StatusCode != 200 {
		return t, fmt.Errorf("failed to get token: expected HTTP 200 but got: %d", resp.StatusCode)
	}

	err = json.NewDecoder(resp.Body).Decode(&t)
	if err != nil {
		return t, err
	}

	return t, err
}

// helper function: POST $SharedExport
// TODO: (BCDA-10498) parameterize request for local and other envs
func (s *SharedBackendSmokeTests) postSharedExport(token string, body io.Reader) (*http.Response, error) {
	client := &http.Client{}
	req, _ := http.NewRequest("POST", s.host+`/api/v3/$shared-export`, body)
	req.Header.Add("Accept", "application/fhir+json")
	req.Header.Add("Prefer", "respond-async")
	req.Header.Add("Authorization", "Bearer "+token)
	req.Header.Add("User-Agent", "bcda-api-smoke-test")

	resp, err := client.Do(req)
	if err != nil {
		return &http.Response{}, err
	}
	defer resp.Body.Close()
	return resp, nil

}

func (s *SharedBackendSmokeTests) getJobStatus(token string, job string) (*http.Response, exportResponse, error) {
	var er exportResponse
	client := &http.Client{}
	req, _ := http.NewRequest("GET", job, nil)
	req.Header.Add("Accept", "application/fhir+json")
	req.Header.Add("Prefer", "respond-async")
	req.Header.Add("Authorization", "Bearer "+token)
	req.Header.Add("User-Agent", "bcda-api-smoke-test")

	resp, err := client.Do(req)
	if err != nil {
		return &http.Response{}, er, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == 200 {
		err = json.NewDecoder(resp.Body).Decode(&er)
		require.NoError(s.T(), err)
		require.NotEmpty(s.T(), er.Output)
		require.Empty(s.T(), er.Err)
	}

	return resp, er, nil

}

func (s *SharedBackendSmokeTests) configureLocalTest() {
	db := database.Connect()
	p := auth.NewProvider(db)
	dpc, err := p.ResetSecret("1db778aa-45eb-428e-99e4-d32c519f9d69")
	require.NoError(s.T(), err)
	nonShared, err := p.ResetSecret("0c527d2e-2e8a-4808-b11d-0fa06baf8254")
	require.NoError(s.T(), err)

	s.sharedAccessACO.ClientID = dpc.ClientID
	s.sharedAccessACO.ClientSecret = dpc.ClientSecret
	s.nonSharedAccessACO.ClientID = nonShared.ClientID
	s.nonSharedAccessACO.ClientSecret = nonShared.ClientSecret

	s.host = "http://localhost:3000"
}

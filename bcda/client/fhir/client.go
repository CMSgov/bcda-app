package fhir

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	models "github.com/CMSgov/bcda-app/bcda/fhir"
)

type Client interface {
	DoBundleRequest(req *http.Request) (bundle *models.Bundle, nextURL *url.URL, err error)

	// DoRaw makes a request and return the raw response from the service
	DoRaw(req *http.Request) (string, error)
}

type BundleEntry map[string]interface{}

func NewClient(httpClient *http.Client, pageSize int) Client {
	if pageSize == 0 {
		return &singleClient{httpClient}
	} else {
		return &client{httpClient, strconv.Itoa(pageSize)}
	}
}

// singleClient ensures that entire bundle response is read in a single response (i.e. no paging)
type singleClient struct {
	httpClient *http.Client
}

// Ensure singleClient satisfies the interface
var _ Client = &singleClient{}

func (c *singleClient) DoBundleRequest(req *http.Request) (bundle *models.Bundle, nextURL *url.URL, err error) {
	// EOB FLOW Step 6a (Unpaginated BFD Request when BB_CLIENT_PAGE_SIZE=0)
	// Explicitly deletes _count so BFD returns the beneficiary's entire EoB history in one
	// HTTP response. Pair streaming with BB_CLIENT_PAGE_SIZE > 0 to bound page size.
	// Ensure that we'll receive the entire bundle response in a single request
	vals := req.URL.Query()
	vals.Del("_count")
	req.URL.RawQuery = vals.Encode()

	b, err := getBundleResponse(c.httpClient, req)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get bundle response: %w", err)
	}
	return b, nil, nil
}

func (c *singleClient) DoRaw(req *http.Request) (string, error) {
	resp, err := getResponse(c.httpClient, req)
	if err != nil {
		return "", fmt.Errorf("failed to get response: %w", err)
	}
	return string(resp), nil
}

// client uses paging (controlled by pageSize) to generate the entire bundle response.
type client struct {
	httpClient *http.Client
	pageSize   string
}

// Ensure client satisfies the interface
var _ Client = &client{}

func (c *client) DoBundleRequest(req *http.Request) (bundle *models.Bundle, nextURL *url.URL, err error) {
	const (
		nextRelation = "next" // Relation that contains the next URL that we should be requesting
	)
	// Set page size to our configured value
	vals := req.URL.Query()
	vals.Set("_count", c.pageSize)
	req.URL.RawQuery = vals.Encode()

	b, err := getBundleResponse(c.httpClient, req)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get bundle response: %w", err)
	}

	var next string
	for _, link := range b.Links {
		if link.Relation == nextRelation {
			next = link.URL
			break
		}
	}

	// We've reached the last page
	if next == "" {
		return b, nil, nil
	}

	url, err := url.Parse(next)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse URL %s: %w", nextURL, err)
	}
	return b, url, nil
}

func (c *client) DoRaw(req *http.Request) (string, error) {
	resp, err := getResponse(c.httpClient, req)
	if err != nil {
		return "", fmt.Errorf("failed to get response: %w", err)
	}
	return string(resp), nil
}

// EOB FLOW Step 9
// Decodes the entire BFD Bundle JSON into models.Bundle (BundleEntry = map[string]interface{}).
//
// NEEDS IMPROVEMENT (PRIMARY MEMORY BOTTLENECK)
// Dynamic map/slice unmarshaling inflates raw JSON by ~5.2x retained live heap (~10.6x total
// allocated bytes in synthetic EoB benchmarks) while body []byte is also still resident in RAM.
// HOW TO FIX:
// - Option 1: Change models.BundleEntry.Resource to json.RawMessage (~79% retained heap reduction).
// - Option 2: Stream resp.Body directly with json.NewDecoder (eliminates full-bundle retention).
func getBundleResponse(c *http.Client, req *http.Request) (*models.Bundle, error) {
	body, err := getResponse(c, req)
	if err != nil {
		return nil, err
	}

	var b models.Bundle
	if err := json.Unmarshal(body, &b); err != nil {
		return nil, err
	}

	return &b, nil
}

// EOB FLOW Step 8
// Reads the entire decompressed BFD response body into []byte via io.ReadAll(resp.Body).
//
// NEEDS IMPROVEMENT
// io.ReadAll starts at 512 B and repeatedly doubles capacity on both success and >=400 error paths.
// HOW TO FIX: If keeping per-page unmarshaling, pre-size buffer via resp.ContentLength
// and cap error reads with io.LimitReader; for direct json.NewDecoder(resp.Body) streaming, decode directly from resp.Body.
func getResponse(c *http.Client, req *http.Request) (body []byte, err error) {
	resp, err := c.Do(req) //#nosec G704
	if err != nil {
		return nil, fmt.Errorf("BFD request failed: %s", err)
	}
	if resp == nil {
		return nil, fmt.Errorf("BFD response is empty")
	}
	defer resp.Body.Close()

	if resp.StatusCode >= http.StatusBadRequest {
		body, err = io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("failed to parse response body %+v", err)
		}
		return nil, fmt.Errorf("received incorrect status code %d body %s",
			resp.StatusCode, string(body))
	}

	body, err = io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	return body, nil
}

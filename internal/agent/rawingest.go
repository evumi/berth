package agent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/evumi/berth/internal/agent/edge"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
)

func classifyRawUploadErr(prefix string, err error) error {
	switch status.Code(err) {
	case codes.NotFound, codes.InvalidArgument, codes.FailedPrecondition, codes.PermissionDenied, codes.ResourceExhausted:
		return fmt.Errorf("%s: %w: %w", prefix, err, edge.ErrPermanentRawBatch)
	default:
		return fmt.Errorf("%s: %w", prefix, err)
	}
}

func newHardenedPresignHTTPClient(dialPolicy netguard.Policy) *http.Client {
	d := &net.Dialer{
		Timeout:        10 * time.Second,
		KeepAlive:      30 * time.Second,
		ControlContext: dialPolicy.Control,
	}
	return &http.Client{
		Timeout: 60 * time.Second,
		Transport: &http.Transport{
			Proxy:                 nil, // never leak presigned URLs to ambient HTTP(S)_PROXY env vars
			DialContext:           d.DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          16,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
		},
		// Never follow redirects on presigned S3/R2 PUTs so signed query tokens
		// can never be forwarded to a third-party host.
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func newPanelRawParquetSink(getClient func() (agentpb.AgentServiceClient, error), getDial func() netguard.Policy, httpClient *http.Client) edge.RawParquetSink {
	return edge.RawParquetSinkFunc(func(ctx context.Context, batch edge.RawParquetBatch) error {
		client, err := getClient()
		if err != nil {
			return err
		}
		grant, err := client.RequestRawParquetUpload(ctx, &agentpb.RawParquetUploadRequest{
			OrgId:     batch.OrgID,
			Dataset:   batch.Dataset,
			DayUtc:    batch.DayUTC,
			SizeBytes: batch.SizeBytes,
			Sha256:    batch.SHA256,
		})
		if err != nil {
			return classifyRawUploadErr("request raw parquet upload grant", err)
		}

		if !grant.GetUsePanelUpload() && grant.GetUploadUrl() != "" {
			var dialPolicy netguard.Policy
			if getDial != nil {
				dialPolicy = getDial()
			}
			hc := httpClient
			if hc == nil {
				hc = newHardenedPresignHTTPClient(dialPolicy)
			}
			if err := putPresignedParquet(ctx, hc, grant.GetUploadUrl(), batch.ParquetRaw, dialPolicy.AllowPrivate); err != nil {
				return err
			}
			_, err = client.CommitRawParquetUpload(ctx, &agentpb.RawParquetBatch{
				OrgId:   batch.OrgID,
				Dataset: batch.Dataset,
				DayUtc:  batch.DayUTC,
				GrantId: grant.GetGrantId(),
			})
			if err != nil {
				return classifyRawUploadErr("commit presigned parquet upload", err)
			}
			return nil
		}

		_, err = client.CommitRawParquetUpload(ctx, &agentpb.RawParquetBatch{
			OrgId:       batch.OrgID,
			Dataset:     batch.Dataset,
			DayUtc:      batch.DayUTC,
			ParquetZstd: batch.ParquetRaw,
		})
		if err != nil {
			return classifyRawUploadErr("upload inline raw parquet batch", err)
		}
		return nil
	})
}

func putPresignedParquet(ctx context.Context, client *http.Client, rawURL string, body []byte, allowHTTP bool) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid presigned upload URL")
	}
	if u.Scheme != "https" && !(allowHTTP && u.Scheme == "http") {
		return fmt.Errorf("presigned upload URL must use https")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, rawURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("presigned parquet PUT failed: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("presigned parquet PUT rejected with HTTP %d", resp.StatusCode)
	}
	return nil
}

package dbbrowse

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

type resetResponse struct {
	Baton   string `json:"baton"`
	Results []struct {
		Type     string `json:"type"`
		Response struct {
			Result struct {
				Rows [][]struct {
					Type  string `json:"type"`
					Value string `json:"value"`
				} `json:"rows"`
			} `json:"result"`
		} `json:"response"`
	} `json:"results"`
}

// resetPreviewLibSQL discovers and drops user schema under the same write transaction.
// Closing the stream rolls back any failure before COMMIT. Credentials and bindings survive.
// Virtual tables go before plain ones: after VACUUM an FTS5 table's helper tables can sort
// ahead of it, and SQLite refuses to drop those on their own.
func resetPreviewLibSQL(ctx context.Context, addr, token string) error {
	hc := &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer hc.CloseIdleConnections()
	baton := ""
	call := func(ctx context.Context, requests []any) (*resetResponse, error) {
		payload := map[string]any{"requests": requests}
		if baton != "" {
			payload["baton"] = baton
		}
		data, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(ctx, "POST", "http://"+addr+"/v2/pipeline", bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := hc.Do(req)
		if err != nil {
			return nil, errors.New("preview reset failed")
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(res.Body, maxOutput+1))
		if err != nil || len(raw) > maxOutput || res.StatusCode != 200 {
			return nil, errors.New("preview reset failed")
		}
		var response resetResponse
		if json.Unmarshal(raw, &response) != nil {
			return nil, errors.New("preview reset failed")
		}
		baton = response.Baton
		if len(response.Results) != len(requests) {
			return nil, errors.New("preview reset failed")
		}
		for _, r := range response.Results {
			if r.Type != "ok" {
				return nil, errors.New("preview reset failed")
			}
		}
		return &response, nil
	}
	defer func() {
		if baton != "" {
			closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_, _ = call(closeCtx, []any{map[string]any{"type": "close"}})
		}
	}()
	execute := func(sql string) any {
		return map[string]any{"type": "execute", "stmt": map[string]any{"sql": sql, "want_rows": true}}
	}
	result, err := call(ctx, []any{execute("PRAGMA foreign_keys=OFF"), execute("BEGIN IMMEDIATE"), execute("SELECT type,name FROM sqlite_schema WHERE type IN ('table','view','trigger') AND substr(name,1,7) <> 'sqlite_' ORDER BY CASE WHEN type='trigger' THEN 0 WHEN type='view' THEN 1 WHEN sql LIKE 'CREATE VIRTUAL TABLE%' THEN 2 ELSE 3 END LIMIT 1001")})
	if err != nil {
		return err
	}
	rows := result.Results[2].Response.Result.Rows
	if len(rows) > 1000 {
		return errors.New("preview schema too large to reset")
	}
	var script strings.Builder
	for _, row := range rows {
		if len(row) != 2 || row[0].Type != "text" || row[1].Type != "text" {
			return errors.New("invalid preview schema")
		}
		kind := strings.ToUpper(row[0].Value)
		if kind != "TABLE" && kind != "VIEW" && kind != "TRIGGER" {
			return errors.New("invalid preview schema")
		}
		script.WriteString("DROP " + kind + " IF EXISTS \"" + strings.ReplaceAll(row[1].Value, "\"", "\"\"") + "\";\n")
	}
	script.WriteString("COMMIT;")
	_, err = call(ctx, []any{map[string]any{"type": "sequence", "sql": script.String()}, map[string]any{"type": "close"}})
	return err
}

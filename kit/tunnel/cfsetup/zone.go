package cfsetup

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// Zone resolves the zone selected at cloudflared login without changing it.
func (e ExecRunner) Zone(ctx context.Context, certPath string) (string, error) {
	return loginZone(ctx, certPath, "https://api.cloudflare.com/client/v4", http.DefaultClient)
}

func loginZone(ctx context.Context, path, apiURL string, client *http.Client) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", errors.New("cannot read cloudflared login certificate")
	}
	var zoneID, token string
	for len(b) > 0 {
		block, rest := pem.Decode(b)
		if block == nil {
			break
		}
		b = rest
		if block.Type != "ARGO TUNNEL TOKEN" {
			continue
		}
		if zoneID != "" || token != "" {
			return "", errors.New("multiple login tokens in certificate")
		}
		var cert struct {
			ZoneID   string `json:"zoneID"`
			Token    string `json:"apiToken"`
			Endpoint string `json:"endpoint"`
		}
		if json.Unmarshal(block.Bytes, &cert) != nil || cert.ZoneID == "" || cert.Token == "" || cert.Endpoint != "" {
			return "", errors.New("unsupported or invalid cloudflared login certificate")
		}
		zoneID, token = cert.ZoneID, cert.Token
	}
	if zoneID == "" || token == "" {
		return "", errors.New("missing cloudflared login token")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL+"/zones/"+url.PathEscape(zoneID), nil)
	if err != nil {
		return "", errors.New("cannot prepare zone lookup")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return "", errors.New("Cloudflare zone lookup failed")
	}
	defer resp.Body.Close()
	var result struct {
		Success bool `json:"success"`
		Result  struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"result"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result) != nil || !result.Success || result.Result.ID != zoneID {
		return "", fmt.Errorf("Cloudflare zone lookup failed (HTTP %d)", resp.StatusCode)
	}
	zone, err := CheckHostname(strings.TrimSpace(result.Result.Name))
	if err != nil {
		return "", errors.New("Cloudflare zone lookup returned an invalid zone name")
	}
	return zone, nil
}

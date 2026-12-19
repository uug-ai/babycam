package owlet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Client calls Ayla's device API and Owlet's camera key service.
type Client struct {
	Auth *Auth
	HTTP *http.Client
}

// Device is a device of the Owlet account on Ayla's cloud (a sock's base
// station, sometimes a camera).
type Device struct {
	DSN              string `json:"dsn"`
	ProductName      string `json:"product_name"`
	Model            string `json:"model"`
	OEMModel         string `json:"oem_model"`
	LANIP            string `json:"lan_ip"`
	ConnectionStatus string `json:"connection_status"`
}

// Property is a datapoint of a device on Ayla's cloud.
type Property struct {
	Name          string          `json:"name"`
	Value         json.RawMessage `json:"value"`
	DataUpdatedAt string          `json:"data_updated_at"`
}

// String returns the value as text (a JSON string unquoted).
func (p Property) String() string {
	var s string
	if err := json.Unmarshal(p.Value, &s); err == nil {
		return s
	}
	return strings.TrimSpace(string(p.Value))
}

// CameraKeys are a camera's ThroughTek Kalay credentials.
type CameraKeys struct {
	UID      string `json:"tutkid"`
	AuthKey  string `json:"authKey"`
	Password string `json:"password"`
}

// Devices lists the account's devices on Ayla's cloud.
func (c *Client) Devices(ctx context.Context) ([]Device, error) {
	var out []struct {
		Device Device `json:"device"`
	}
	if err := c.ayla(ctx, http.MethodGet, "/devices.json", nil, &out); err != nil {
		return nil, err
	}
	devices := make([]Device, 0, len(out))
	for _, d := range out {
		devices = append(devices, d.Device)
	}
	return devices, nil
}

// Properties reads a device's properties, by name.
func (c *Client) Properties(ctx context.Context, dsn string) (map[string]Property, error) {
	var out []struct {
		Property Property `json:"property"`
	}
	if err := c.ayla(ctx, http.MethodGet, "/dsns/"+dsn+"/properties.json", nil, &out); err != nil {
		return nil, err
	}
	props := make(map[string]Property, len(out))
	for _, p := range out {
		props[p.Property.Name] = p.Property
	}
	return props, nil
}

// Activate sets APP_ACTIVE, as the Owlet app does while it is open: the
// sock only sends fresh real-time vitals while it is set.
func (c *Client) Activate(ctx context.Context, dsn string) error {
	body := map[string]any{"datapoint": map[string]any{"metadata": map[string]any{}, "value": 1}}
	return c.ayla(ctx, http.MethodPost, "/dsns/"+dsn+"/properties/APP_ACTIVE/datapoints.json", body, nil)
}

// CameraKeys asks Owlet's key service for a camera's Kalay credentials.
func (c *Client) CameraKeys(ctx context.Context, dsn string) (CameraKeys, error) {
	id, err := c.Auth.IDToken(ctx)
	if err != nil {
		return CameraKeys{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf(c.Auth.Region.CameraKeysURL, dsn), nil)
	if err != nil {
		return CameraKeys{}, err
	}
	req.Header.Set("Authorization", id)
	var keys CameraKeys
	if err := do(c.HTTP, req, "camera keys", &keys); err != nil {
		var ae *AuthError
		if errors.As(err, &ae) && ae.Status == http.StatusForbidden {
			return CameraKeys{}, fmt.Errorf("%s is not a camera of this Owlet account (check the DSN: it starts with the letter O): %w", dsn, err)
		}
		return CameraKeys{}, err
	}
	if keys.UID == "" || keys.Password == "" {
		return CameraKeys{}, fmt.Errorf("owlet camera keys for %s: incomplete answer", dsn)
	}
	return keys, nil
}

// ayla calls the Ayla device API, signing in again once when the token is
// refused.
func (c *Client) ayla(ctx context.Context, method, path string, in, out any) error {
	for attempt := 0; ; attempt++ {
		token, err := c.Auth.AylaToken(ctx)
		if err != nil {
			return err
		}
		var body *bytes.Reader
		if in != nil {
			b, err := json.Marshal(in)
			if err != nil {
				return err
			}
			body = bytes.NewReader(b)
		} else {
			body = bytes.NewReader(nil)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.Auth.Region.APIURL+path, body)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "auth_token "+token)
		req.Header.Set("Accept", "application/json")
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		err = do(c.HTTP, req, "Ayla "+path, out)
		var ae *AuthError
		if attempt == 0 && errors.As(err, &ae) && ae.Status == http.StatusUnauthorized {
			c.Auth.ForgetAyla()
			continue
		}
		return err
	}
}

package routeros

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type Client struct {
	baseURL    string
	username   string
	password   string
	httpClient *http.Client
}

type AccountAccess struct {
	Username string
	Group    string
	Policies []string
	Writable bool
}

func (c *Client) AccountAccess(ctx context.Context, username string) (AccountAccess, error) {
	var users []struct {
		Name  string `json:"name"`
		Group string `json:"group"`
	}
	if err := c.getJSON(ctx, "/rest/user", &users); err != nil {
		return AccountAccess{}, err
	}
	username = strings.TrimSpace(username)
	group := ""
	for _, user := range users {
		if user.Name == username {
			group = strings.TrimSpace(user.Group)
			break
		}
	}
	if group == "" {
		return AccountAccess{}, errors.New("current RouterOS user was not found")
	}
	var groups []struct {
		Name   string `json:"name"`
		Policy string `json:"policy"`
	}
	if err := c.getJSON(ctx, "/rest/user/group", &groups); err != nil {
		return AccountAccess{}, err
	}
	for _, candidate := range groups {
		if strings.TrimSpace(candidate.Name) != group {
			continue
		}
		policies, writable := normalizeAccountPolicies(candidate.Policy)
		return AccountAccess{Username: username, Group: group, Policies: policies, Writable: writable}, nil
	}
	return AccountAccess{}, errors.New("current RouterOS user group was not found")
}

func normalizeAccountPolicies(value string) ([]string, bool) {
	policies := make([]string, 0)
	writable := false
	for _, item := range strings.Split(value, ",") {
		item = strings.ToLower(strings.TrimSpace(item))
		if item == "" || strings.HasPrefix(item, "!") {
			continue
		}
		policies = append(policies, item)
		writable = writable || item == "write"
	}
	return policies, writable
}

type HTTPError struct {
	Path       string
	StatusCode int
	Status     string
	Detail     string
}

func (e *HTTPError) Error() string {
	message := fmt.Sprintf("request %s: unexpected status %s", e.Path, e.Status)
	if detail := strings.TrimSpace(e.Detail); detail != "" {
		return message + ": " + detail
	}
	return message
}

func routerOSErrorDetail(reader io.Reader, credentials ...string) string {
	body, err := io.ReadAll(io.LimitReader(reader, 8<<10))
	if err != nil {
		return ""
	}
	sanitizeAndBound := func(value string) string {
		value = sanitizeMutationText(value, credentialValue(credentials, 0), credentialValue(credentials, 1))
		if len(value) > maxMutationDetailBytes {
			return value[:maxMutationDetailBytes]
		}
		return value
	}
	var payload struct {
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	if json.Unmarshal(body, &payload) == nil {
		parts := make([]string, 0, 2)
		if value := strings.TrimSpace(payload.Message); value != "" {
			parts = append(parts, value)
		}
		if value := strings.TrimSpace(payload.Detail); value != "" {
			parts = append(parts, value)
		}
		if len(parts) > 0 {
			return sanitizeAndBound(strings.Join(parts, ": "))
		}
	}
	return sanitizeAndBound(strings.TrimSpace(string(body)))
}

func credentialValue(credentials []string, index int) string {
	if index >= len(credentials) {
		return ""
	}
	return credentials[index]
}

func newReadTransport() *http.Transport {
	var transport *http.Transport
	if defaultTransport, ok := http.DefaultTransport.(*http.Transport); ok && defaultTransport != nil {
		transport = defaultTransport.Clone()
	} else {
		transport = &http.Transport{}
	}
	transport.Proxy = nil
	transport.IdleConnTimeout = 20 * time.Second
	transport.MaxIdleConns = 16
	transport.MaxIdleConnsPerHost = 8
	return transport
}

func NewClient(baseURL, username, password string) *Client {
	return &Client{
		baseURL:  strings.TrimRight(baseURL, "/"),
		username: username,
		password: password,
		httpClient: &http.Client{
			Timeout:   15 * time.Second,
			Transport: newReadTransport(),
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
					return errors.New("cross-host redirect denied")
				}
				return nil
			},
		},
	}
}

// CloseIdleConnections releases idle pooled connections owned by this client
// without affecting http.DefaultTransport or other clients.
func (c *Client) CloseIdleConnections() {
	if c != nil && c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

func (c *Client) SystemResource(ctx context.Context) (SystemResource, error) {
	var resource SystemResource
	err := c.getJSON(ctx, "/rest/system/resource", &resource)
	return resource, err
}

func (c *Client) SystemResourceCPU(ctx context.Context) ([]SystemResourceCPU, error) {
	var payload []SystemResourceCPU
	err := c.getJSON(ctx, "/rest/system/resource/cpu", &payload)
	return payload, err
}

func (c *Client) SystemResourceIRQs(ctx context.Context) ([]SystemResourceIRQ, error) {
	var payload []SystemResourceIRQ
	err := c.getJSON(ctx, "/rest/system/resource/irq", &payload)
	return payload, err
}

func (c *Client) SystemResourceHardware(ctx context.Context) ([]SystemResourceHardware, error) {
	var payload []SystemResourceHardware
	err := c.getJSON(ctx, "/rest/system/resource/hardware", &payload)
	return payload, err
}

func (c *Client) SystemHealth(ctx context.Context) (SystemHealth, error) {
	var payload json.RawMessage
	if err := c.getJSON(ctx, "/rest/system/health", &payload); err != nil {
		return SystemHealth{}, err
	}
	type row struct {
		HealthSensor
		State            string `json:"state"`
		StateAfterReboot string `json:"state-after-reboot"`
	}
	var rows []row
	if err := json.Unmarshal(payload, &rows); err != nil {
		var single row
		if err := json.Unmarshal(payload, &single); err != nil {
			return SystemHealth{}, fmt.Errorf("decode system health response: %w", err)
		}
		rows = []row{single}
	}
	var health SystemHealth
	for _, entry := range rows {
		if entry.State != "" {
			health.State, health.StateAfterReboot = entry.State, entry.StateAfterReboot
		}
		if entry.Name != "" && entry.Value != "" {
			health.Sensors = append(health.Sensors, entry.HealthSensor)
		}
	}
	return health, nil
}

func (c *Client) Interfaces(ctx context.Context) ([]Interface, error) {
	var payload []Interface
	err := c.getJSON(ctx, "/rest/interface", &payload)
	return payload, err
}

func (c *Client) EthernetInterfaces(ctx context.Context) ([]EthernetInterface, error) {
	var payload []EthernetInterface
	err := c.getJSON(ctx, "/rest/interface/ethernet", &payload)
	return payload, err
}

func (c *Client) MonitorTraffic(ctx context.Context, interfaceName string) (MonitorTrafficEntry, error) {
	body, err := json.Marshal(map[string]string{
		"interface": interfaceName,
		"once":      "",
	})
	if err != nil {
		return MonitorTrafficEntry{}, fmt.Errorf("marshal monitor request: %w", err)
	}
	var payload []MonitorTrafficEntry
	if err := c.postJSON(ctx, "/rest/interface/monitor-traffic", body, &payload); err != nil {
		return MonitorTrafficEntry{}, err
	}
	if len(payload) == 0 {
		return MonitorTrafficEntry{}, fmt.Errorf("monitor traffic: empty response for %s", interfaceName)
	}
	return payload[0], nil
}

func (c *Client) IPAddresses(ctx context.Context) ([]IPAddress, error) {
	var payload []IPAddress
	err := c.getJSON(ctx, "/rest/ip/address", &payload)
	return payload, err
}

func (c *Client) IPv6Addresses(ctx context.Context) ([]IPv6Address, error) {
	var payload []IPv6Address
	err := c.getJSON(ctx, "/rest/ipv6/address", &payload)
	return payload, err
}

func (c *Client) InterfaceLists(ctx context.Context) ([]InterfaceList, error) {
	var payload []InterfaceList
	return payload, c.getJSON(ctx, "/rest/interface/list", &payload)
}
func (c *Client) InterfaceListMembers(ctx context.Context) ([]InterfaceListMember, error) {
	var payload []InterfaceListMember
	return payload, c.getJSON(ctx, "/rest/interface/list/member", &payload)
}
func (c *Client) DHCPServers(ctx context.Context) ([]DHCPServer, error) {
	var payload []DHCPServer
	return payload, c.getJSON(ctx, "/rest/ip/dhcp-server", &payload)
}
func (c *Client) PPPoEClients(ctx context.Context) ([]PPPoEClient, error) {
	var payload []PPPoEClient
	return payload, c.getJSON(ctx, "/rest/interface/pppoe-client", &payload)
}
func (c *Client) VLANInterfaces(ctx context.Context) ([]VLANInterface, error) {
	var payload []VLANInterface
	return payload, c.getJSON(ctx, "/rest/interface/vlan", &payload)
}
func (c *Client) BridgePorts(ctx context.Context) ([]BridgePort, error) {
	var payload []BridgePort
	return payload, c.getJSON(ctx, "/rest/interface/bridge/port", &payload)
}
func (c *Client) DHCPClients(ctx context.Context) ([]DHCPClient, error) {
	var payload []DHCPClient
	return payload, c.getJSON(ctx, "/rest/ip/dhcp-client", &payload)
}
func (c *Client) IPv6NDs(ctx context.Context) ([]IPv6ND, error) {
	var payload []IPv6ND
	return payload, c.getJSON(ctx, "/rest/ipv6/nd", &payload)
}
func (c *Client) IPv6NDPrefixes(ctx context.Context) ([]IPv6NDPrefix, error) {
	var payload []IPv6NDPrefix
	return payload, c.getJSON(ctx, "/rest/ipv6/nd/prefix", &payload)
}

func (c *Client) DHCPLeases(ctx context.Context) ([]DHCPLease, error) {
	var payload []DHCPLease
	err := c.getJSON(ctx, "/rest/ip/dhcp-server/lease", &payload)
	return payload, err
}

func (c *Client) ARPEntries(ctx context.Context) ([]ARPEntry, error) {
	var payload []ARPEntry
	err := c.getJSON(ctx, "/rest/ip/arp", &payload)
	return payload, err
}

func (c *Client) IPv6Neighbors(ctx context.Context) ([]IPv6Neighbor, error) {
	var payload []IPv6Neighbor
	err := c.getJSON(ctx, "/rest/ipv6/neighbor", &payload)
	return payload, err
}

// connectionProperties matches FirewallConnection. The connection table is the
// largest response the router serves and is read every second while terminals
// are on screen, so the router should not serialize fields nobody reads.
const connectionProperties = ".id,protocol,src-address,src-port,dst-address,dst-port,reply-src-address,reply-src-port,reply-dst-address,reply-dst-port,orig-bytes,repl-bytes,orig-rate,repl-rate,assured,seen-reply,connection-mark,routing-mark"

func (c *Client) FirewallConnectionsV4(ctx context.Context) ([]FirewallConnection, error) {
	return c.firewallConnections(ctx, "/rest/ip/firewall/connection")
}

func (c *Client) FirewallConnectionsV6(ctx context.Context) ([]FirewallConnection, error) {
	return c.firewallConnections(ctx, "/rest/ipv6/firewall/connection")
}

// firewallConnections falls back to the plain listing on 404: RouterOS 7.23
// sometimes answers a field-limited read that way when connections expire while
// it is listing them.
func (c *Client) firewallConnections(ctx context.Context, path string) ([]FirewallConnection, error) {
	var payload []FirewallConnection
	err := c.getJSON(ctx, path+"?.proplist="+connectionProperties, &payload)
	var httpErr *HTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
		payload = nil
		err = c.getJSON(ctx, path, &payload)
	}
	return payload, err
}

func (c *Client) SimpleQueues(ctx context.Context) ([]SimpleQueue, error) {
	var payload []SimpleQueue
	err := c.getJSON(ctx, "/rest/queue/simple", &payload)
	return payload, err
}

func (c *Client) QueueTrees(ctx context.Context) ([]QueueTree, error) {
	var payload []QueueTree
	err := c.getJSON(ctx, "/rest/queue/tree", &payload)
	return payload, err
}

func (c *Client) MangleRules(ctx context.Context) ([]FirewallRule, error) {
	var payload []FirewallRule
	err := c.getJSON(ctx, "/rest/ip/firewall/mangle", &payload)
	return payload, err
}

func (c *Client) RoutingRules(ctx context.Context) ([]RoutingRule, error) {
	var payload []RoutingRule
	err := c.getJSON(ctx, "/rest/routing/rule", &payload)
	return payload, err
}

func (c *Client) IPRoutes(ctx context.Context) ([]IPRoute, error) {
	var payload []IPRoute
	err := c.getJSON(ctx, "/rest/ip/route", &payload)
	return payload, err
}

func (c *Client) IPPools(ctx context.Context) ([]IPPool, error) {
	var payload []IPPool
	err := c.getJSON(ctx, "/rest/ip/pool", &payload)
	return payload, err
}

func (c *Client) RoutingRoutes(ctx context.Context) ([]RoutingRoute, error) {
	var payload []RoutingRoute
	err := c.getJSON(ctx, "/rest/routing/route", &payload)
	return payload, err
}

func (c *Client) getJSON(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return fmt.Errorf("build request %s: %w", path, err)
	}
	return c.do(req, out)
}

func (c *Client) postJSON(ctx context.Context, path string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request %s: %w", path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	return c.do(req, out)
}

func (c *Client) do(req *http.Request, out any) error {
	req.SetBasicAuth(c.username, c.password)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("request %s: %w", req.URL.Path, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &HTTPError{
			Path:       req.URL.Path,
			StatusCode: resp.StatusCode,
			Status:     sanitizeMutationText(resp.Status, c.username, c.password),
			Detail:     routerOSErrorDetail(resp.Body, c.username, c.password),
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode %s: %w", req.URL.Path, err)
	}
	return nil
}

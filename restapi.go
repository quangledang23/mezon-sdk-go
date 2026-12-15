package mezon

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/quangledang23/mezon-sdk-go/api"
	"github.com/quangledang23/mezon-sdk-go/rtapi"
	"google.golang.org/protobuf/proto"
)

func protoUnmarshal(b []byte, m proto.Message) error { return proto.Unmarshal(b, m) }

// MezonApi is the REST client for the Mezon server, port of src/api.ts. Request
// and response bodies are protobuf (Content-Type/Accept: application/proto)
// posted to the /mezon.api.Mezon/<Method> endpoints, except authentication
// which posts JSON.
type MezonApi struct {
	APIKey string
	// BasePath is the scheme://host:port the HTTP requests go to. Once the
	// client is in use, change it with SetBasePath and read it with
	// CurrentBasePath: a reconnect may move the client to another gateway node
	// while requests are in flight.
	BasePath string
	Timeout  time.Duration
	client   *http.Client
	baseMu   sync.RWMutex

	// socket, when set and open, carries the /mezon.api.Mezon/ requests as
	// ApiRequestEvent frames over the realtime connection instead of HTTP (port
	// of MezonTransport in mezon-js transport.ts). HTTP remains the fallback
	// when the socket is down (port of the client's autoFallbackHttp).
	socket *DefaultSocket
}

// NewMezonApi creates a REST client.
func NewMezonApi(apiKey, basePath string, timeout time.Duration) *MezonApi {
	if timeout <= 0 {
		timeout = 7 * time.Second
	}
	return &MezonApi{
		APIKey:   apiKey,
		BasePath: basePath,
		Timeout:  timeout,
		client:   &http.Client{Timeout: timeout},
	}
}

// SetBasePath points the client at another API node, port of
// MezonApi.setBasePath. Safe to call while requests are in flight.
func (a *MezonApi) SetBasePath(basePath string) {
	a.baseMu.Lock()
	a.BasePath = basePath
	a.baseMu.Unlock()
}

// CurrentBasePath returns the scheme://host:port requests currently go to. It
// follows SetBasePath, so after a reconnect moves the client to another node it
// returns that node. Use it instead of reading BasePath while the client is in
// use, for example to send raw HTTP requests to the same node as the SDK.
func (a *MezonApi) CurrentBasePath() string {
	a.baseMu.RLock()
	defer a.baseMu.RUnlock()
	return a.BasePath
}

// HealthyEndpoint is the gateway's answer to GetHealthyEndpoint: the node a
// session should talk to. Fields the gateway leaves out are empty.
type HealthyEndpoint struct {
	APIURL    string     `json:"api_url"`
	WsURL     string     `json:"ws_url"`
	TcpURL    string     `json:"tcp_url"`
	SessionID string     `json:"session_id"`
	UserID    flexString `json:"user_id"`
}

// flexString decodes a JSON string or a bare number into a string, so an id
// the gateway serializes as a number does not fail the whole payload.
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		*f = flexString(v)
		return nil
	}
	if string(b) != "null" {
		*f = flexString(b)
	}
	return nil
}

// HealthyEndpointQuery tells the gateway why GetHealthyEndpoint is asked, so it
// can steer the client away from the node that failed it (port of
// BuildEndpointPath in Mezon.NET 2.3.0).
type HealthyEndpointQuery struct {
	// CurrentEndpointID is the node the client failed on, see
	// HealthyEndpointID. 0 means unknown (any other host, dev gateways).
	CurrentEndpointID int
	// ReasonCode, when non-nil, is sent as reason_code.
	ReasonCode *int
	// GeoIP, when non-empty, is sent as geo_ip.
	GeoIP string
}

// HealthyEndpointID maps the host of a socket endpoint ("sock2.mezon.ai",
// "sock2.mezon.ai:443", "wss://sock2.mezon.ai/ws?...") to the id the gateway
// knows it by: sock=1, sock2=2, sock3=3, anything else 0.
func HealthyEndpointID(hostOrURL string) int {
	switch endpointHost(hostOrURL) {
	case "sock.mezon.ai":
		return 1
	case "sock2.mezon.ai":
		return 2
	case "sock3.mezon.ai":
		return 3
	}
	return 0
}

// endpointHost extracts the lower-cased host from a host, host:port or URL.
func endpointHost(hostOrURL string) string {
	v := strings.TrimSpace(hostOrURL)
	if i := strings.Index(v, "://"); i >= 0 {
		v = v[i+3:]
	}
	if i := strings.IndexAny(v, "/?#"); i >= 0 {
		v = v[:i]
	}
	if h, _, err := net.SplitHostPort(v); err == nil {
		v = h
	}
	return strings.TrimSuffix(strings.ToLower(v), ".")
}

// GetHealthyEndpoint asks the gateway for a healthy node for the session,
// port of getHealthyEndpoint (mezon-sdk v2.8.67). credential is the session id,
// or the session token on servers that issue no session id. Call it on a
// client whose BasePath is the login gateway, not a node.
//
// An optional query reports the node that failed (current_endpoint_id, plus
// reason_code/geo_ip when set) so the gateway does not hand the same node
// back; without one the request carries no query string.
//
// status is the HTTP status, 0 with a non-nil error when the gateway could
// not be reached. The payload is nil unless the gateway answered 2xx with a
// decodable body; a 401/403 status means the session is no longer accepted.
func (a *MezonApi) GetHealthyEndpoint(credential string, query ...HealthyEndpointQuery) (payload *HealthyEndpoint, status int, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), a.Timeout)
	defer cancel()
	endpoint := strings.TrimRight(a.CurrentBasePath(), "/") + "/v2/healthy/endpoint"
	if len(query) > 0 {
		q := url.Values{}
		q.Set("current_endpoint_id", strconv.Itoa(query[0].CurrentEndpointID))
		if query[0].ReasonCode != nil {
			q.Set("reason_code", strconv.Itoa(*query[0].ReasonCode))
		}
		if v := strings.TrimSpace(query[0].GeoIP); v != "" {
			q.Set("geo_ip", v)
		}
		endpoint += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+credential)
	res, err := a.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, res.StatusCode, nil
	}
	data, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, res.StatusCode, nil
	}
	out := &HealthyEndpoint{}
	if json.Unmarshal(data, out) != nil {
		return nil, res.StatusCode, nil
	}
	return out, res.StatusCode, nil
}

// doProto sends a protobuf request to path and decodes the protobuf response,
// preferring the realtime socket and falling back to HTTP POST.
func (a *MezonApi) doProto(bearer, path string, req, resp proto.Message) error {
	data, err := a.doRaw(bearer, path, req)
	if err != nil {
		return err
	}
	if resp != nil && len(data) > 0 {
		// An abridged API response may carry 0x00 alignment padding that a
		// strict decoder rejects; cut at the end of the well-formed message.
		return proto.Unmarshal(data[:protoMessageLength(data)], resp)
	}
	return nil
}

// doRaw sends a protobuf request to path and returns the undecoded response
// body, preferring the realtime socket and falling back to HTTP POST. It is
// the shared core of doProto, and used directly by endpoints whose body is
// not (always) a proto message (see GenerateMeetToken).
func (a *MezonApi) doRaw(bearer, path string, req proto.Message) ([]byte, error) {
	var body []byte
	if req != nil {
		b, err := proto.Marshal(req)
		if err != nil {
			return nil, err
		}
		body = b
	}
	if data, handled, err := a.doRawSocket(path, body); handled {
		return data, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), a.Timeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, a.CurrentBasePath()+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/proto")
	httpReq.Header.Set("Accept", "application/proto")
	if bearer != "" {
		httpReq.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := a.client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	data, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 400 {
		return nil, fmt.Errorf("mezon api %s: status %d: %s", path, res.StatusCode, string(data))
	}
	return data, nil
}

// AttachSocket routes this client's /mezon.api.Mezon/ requests over the given
// realtime socket whenever it is open (see doRawSocket). MezonClient wires
// this up automatically; it is exported for low-level socket users.
func (a *MezonApi) AttachSocket(s *DefaultSocket) { a.socket = s }

// doRawSocket routes a /mezon.api.Mezon/ request over the realtime socket.
// handled=false means the caller must fall back to HTTP: the socket is unset
// or down, the endpoint has no ApiNameEnum index, or the send failed at the
// transport level. An API-level failure (non-zero response code) is a real
// server answer and is returned as the final error, not retried over HTTP.
func (a *MezonApi) doRawSocket(path string, body []byte) ([]byte, bool, error) {
	s := a.socket
	if s == nil || !s.IsOpen() {
		return nil, false, nil
	}
	name := strings.TrimPrefix(path, "/mezon.api.Mezon/")
	if name == path {
		return nil, false, nil
	}
	if _, ok := apiIndexFromName(name); !ok {
		return nil, false, nil
	}
	respBody, err := s.sendApiRequest(name, body)
	if err != nil {
		if errors.Is(err, ErrSocketClosed) || errors.Is(err, ErrSendTimeout) {
			return nil, false, nil
		}
		return nil, true, err
	}
	return respBody, true, nil
}

// MezonAuthenticate authenticates an app/bot and returns its session, port of
// mezonAuthenticate. The body is JSON, the response protobuf.
func (a *MezonApi) MezonAuthenticate(botID, apiKey string) (*api.Session, error) {
	bodyObj := map[string]any{
		"account": map[string]any{"appid": botID, "token": apiKey},
	}
	body, err := json.Marshal(bodyObj)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), a.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.CurrentBasePath()+"/v2/apps/authenticate/token", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/x-protobuf")
	// Basic auth: username is the token, password is empty, matching the TS SDK
	// (sessionManager.authenticate calls mezonAuthenticate(apiKey, "", ...), and
	// api.ts builds "Basic " + base64(basicAuthUsername + ":" + basicAuthPassword)).
	if apiKey != "" {
		cred := base64.StdEncoding.EncodeToString([]byte(apiKey + ":"))
		req.Header.Set("Authorization", "Basic "+cred)
	}
	res, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 400 {
		return nil, fmt.Errorf("authenticate: status %d: %s", res.StatusCode, string(data))
	}
	sess := &api.Session{}
	if err := proto.Unmarshal(data, sess); err != nil {
		return nil, err
	}
	return sess, nil
}

// Call invokes an arbitrary /mezon.api.Mezon/ endpoint by API name (see
// apiname.go for the known names), for endpoints without a dedicated wrapper.
// req/resp may be nil for empty request/response bodies. Like every API call
// it rides the realtime socket when open and falls back to HTTP.
func (a *MezonApi) Call(bearer, apiName string, req, resp proto.Message) error {
	return a.doProto(bearer, "/mezon.api.Mezon/"+apiName, req, resp)
}

// SendChannelMessage sends a chat message via the API endpoint, port of
// client.sendChannelMessageApi (mezon-js v2.15.66). Like the other API
// methods it rides the realtime socket when open and falls back to HTTP —
// making it a way to send messages while the socket is down. req.Content
// must already be the JSON-serialized content string (see marshalContent).
func (a *MezonApi) SendChannelMessage(bearer string, req *rtapi.ChannelMessageSend) (*rtapi.ChannelMessageAck, error) {
	resp := &rtapi.ChannelMessageAck{}
	if err := a.doProto(bearer, "/mezon.api.Mezon/SendChannelMessage", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// CreateChannelDesc creates a channel, port of createChannelDesc.
func (a *MezonApi) CreateChannelDesc(bearer string, req *api.CreateChannelDescRequest) (*api.ChannelDescription, error) {
	resp := &api.ChannelDescription{}
	if err := a.doProto(bearer, "/mezon.api.Mezon/CreateChannelDesc", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// DeleteChannelDesc deletes a channel, port of deleteChannelDesc.
func (a *MezonApi) DeleteChannelDesc(bearer, clanID, channelID string) error {
	req := &api.DeleteChannelDescRequest{
		ClanId:    atoiID(clanID),
		ChannelId: atoiID(channelID),
	}
	return a.doProto(bearer, "/mezon.api.Mezon/DeleteChannelDesc", req, nil)
}

// ListClanDescs lists the clans the bot belongs to, port of listClanDescs.
func (a *MezonApi) ListClanDescs(bearer string, limit, state int32, cursor string) (*api.ClanDescList, error) {
	req := &api.ListClanDescRequest{Limit: limit, State: state, Cursor: cursor}
	resp := &api.ClanDescList{}
	if err := a.doProto(bearer, "/mezon.api.Mezon/ListClanDescs", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// ListChannelDetail returns a channel's detail, port of listChannelDetail.
func (a *MezonApi) ListChannelDetail(bearer, channelID string) (*api.ChannelDescription, error) {
	req := &api.ListChannelDetailRequest{ChannelId: atoiID(channelID)}
	resp := &api.ChannelDescription{}
	if err := a.doProto(bearer, "/mezon.api.Mezon/ListChannelDetail", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// ListChannelDescs lists channels, port of listChannelDescs.
func (a *MezonApi) ListChannelDescs(bearer string, channelType int32, clanID string, limit, state int32, cursor string, isMobile bool) (*api.ChannelDescList, error) {
	req := &api.ListChannelDescsRequest{
		Limit:       limit,
		State:       state,
		Cursor:      cursor,
		ClanId:      atoiID(clanID),
		ChannelType: channelType,
		IsMobile:    isMobile,
	}
	resp := &api.ChannelDescList{}
	if err := a.doProto(bearer, "/mezon.api.Mezon/ListChannelDescs", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// ListChannelVoiceUsers lists users in voice channels, port of listChannelVoiceUsers.
func (a *MezonApi) ListChannelVoiceUsers(bearer, clanID string, limit int32) (*api.VoiceChannelUserList, error) {
	req := &api.ListChannelUsersRequest{ClanId: atoiID(clanID), Limit: limit}
	resp := &api.VoiceChannelUserList{}
	if err := a.doProto(bearer, "/mezon.api.Mezon/ListChannelVoiceUsers", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// ListRoles lists clan roles, port of listRoles.
func (a *MezonApi) ListRoles(bearer, clanID string, limit, state int32, cursor string) (*api.RoleListEventResponse, error) {
	req := &api.RoleListEventRequest{ClanId: atoiID(clanID), Limit: limit, State: state, Cursor: cursor}
	resp := &api.RoleListEventResponse{}
	if err := a.doProto(bearer, "/mezon.api.Mezon/ListRoles", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// UpdateRole updates a role, port of updateRole.
func (a *MezonApi) UpdateRole(bearer string, req *api.UpdateRoleRequest) error {
	return a.doProto(bearer, "/mezon.api.Mezon/UpdateRole", req, nil)
}

// CreateRole creates a clan role and returns it, port of createRole.
func (a *MezonApi) CreateRole(bearer string, req *api.CreateRoleRequest) (*api.Role, error) {
	resp := &api.Role{}
	if err := a.doProto(bearer, "/mezon.api.Mezon/CreateRole", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// DeleteRole deletes a clan role, port of deleteRole.
func (a *MezonApi) DeleteRole(bearer, roleID, clanID string) error {
	req := &api.DeleteRoleRequest{RoleId: atoiID(roleID), ClanId: atoiID(clanID)}
	return a.doProto(bearer, "/mezon.api.Mezon/DeleteRole", req, nil)
}

// UpdateChannelPrivate toggles a channel between public and private, port of
// updateChannelPrivate. RoleIds/UserIds grant access when turning private.
func (a *MezonApi) UpdateChannelPrivate(bearer string, req *api.ChangeChannelPrivateRequest) error {
	return a.doProto(bearer, "/mezon.api.Mezon/UpdateChannelPrivate", req, nil)
}

// AddRolesChannelDesc grants roles access to a private channel, port of
// addRolesChannelDesc.
func (a *MezonApi) AddRolesChannelDesc(bearer string, req *api.AddRoleChannelDescRequest) error {
	return a.doProto(bearer, "/mezon.api.Mezon/AddRolesChannelDesc", req, nil)
}

// SetRoleChannelPermission sets per-channel permission overrides for a role or
// user, port of setRoleChannelPermission.
func (a *MezonApi) SetRoleChannelPermission(bearer string, req *api.UpdateRoleChannelRequest) error {
	return a.doProto(bearer, "/mezon.api.Mezon/SetRoleChannelPermission", req, nil)
}

// GetListPermission lists the permission definitions (id/slug/title) known to
// the server, port of getListPermission.
func (a *MezonApi) GetListPermission(bearer string) (*api.PermissionList, error) {
	resp := &api.PermissionList{}
	if err := a.doProto(bearer, "/mezon.api.Mezon/GetListPermission", nil, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// AddQuickMenuAccess adds a quick-menu entry, port of addQuickMenuAccess.
func (a *MezonApi) AddQuickMenuAccess(bearer string, req *api.QuickMenuAccess) error {
	return a.doProto(bearer, "/mezon.api.Mezon/AddQuickMenuAccess", req, nil)
}

// ListQuickMenuAccess lists quick-menu entries, port of listQuickMenuAccess.
//
// Deprecated: the server rejects this call with 403 for bot sessions.
func (a *MezonApi) ListQuickMenuAccess(bearer, botID, channelID string, menuType int32) (*api.QuickMenuAccessList, error) {
	req := &api.ListQuickMenuAccessRequest{BotId: atoiID(botID), ChannelId: atoiID(channelID), MenuType: menuType}
	resp := &api.QuickMenuAccessList{}
	if err := a.doProto(bearer, "/mezon.api.Mezon/ListQuickMenuAccess", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// CreatePoll creates a poll in a channel, port of createPoll (mezon-sdk
// v2.16). Zero ids are sent as 0, matching the TS "0" defaults. Bots may call
// every poll endpoint except VotePoll.
func (a *MezonApi) CreatePoll(bearer string, req *api.CreatePollRequest) (*api.CreatePollResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("mezon: CreatePoll requires a request body")
	}
	resp := &api.CreatePollResponse{}
	if err := a.doProto(bearer, "/mezon.api.Mezon/CreatePoll", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// ClosePoll closes a poll (creator only), port of closePoll. The poll is
// located by pollID, or by messageID + channelID when pollID is empty.
func (a *MezonApi) ClosePoll(bearer, pollID, messageID, channelID string) error {
	req := &api.ClosePollRequest{PollId: atoiID(pollID), MessageId: atoiID(messageID), ChannelId: atoiID(channelID)}
	return a.doProto(bearer, "/mezon.api.Mezon/ClosePoll", req, nil)
}

// GetPoll returns a poll with its current results and voter details, port of
// getPoll. The poll is located by pollID, or by messageID + channelID when
// pollID is empty.
func (a *MezonApi) GetPoll(bearer, pollID, messageID, channelID string) (*api.GetPollResponse, error) {
	req := &api.GetPollRequest{PollId: atoiID(pollID), MessageId: atoiID(messageID), ChannelId: atoiID(channelID)}
	resp := &api.GetPollResponse{}
	if err := a.doProto(bearer, "/mezon.api.Mezon/GetPoll", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// GenerateMeetToken issues an SFU (voice/meeting) access token for a channel,
// port of generateMeetToken. The server answers either with a
// GenerateMeetTokenResponse proto or, on older deployments, with the bare JWT
// text; both shapes are normalized into the response struct
// (decodeGenerateMeetTokenResponse in api.ts).
//
// req.CurrentEndpointId is optional: nil leaves it off the wire, while a
// pointer to 0 sends an explicit zero (the server tells the two apart), port
// of the explicit `current_endpoint_id === 0` write in mezon-sdk v2.8.66.
func (a *MezonApi) GenerateMeetToken(bearer string, req *api.GenerateMeetTokenRequest) (*api.GenerateMeetTokenResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("mezon: GenerateMeetToken requires a request body")
	}
	data, err := a.doRaw(bearer, "/mezon.api.Mezon/GenerateMeetToken", req)
	if err != nil {
		return nil, err
	}
	return decodeGenerateMeetTokenResponse(data), nil
}

// decodeGenerateMeetTokenResponse treats the body as a proto when it starts
// with the tag of field 1 or 2 (0x0a / 0x12) and decodes cleanly; anything
// else is the raw token text.
func decodeGenerateMeetTokenResponse(data []byte) *api.GenerateMeetTokenResponse {
	body := trimAbridgedPadding(data)
	if len(body) == 0 {
		return &api.GenerateMeetTokenResponse{}
	}
	if body[0] == 0x0a || body[0] == 0x12 {
		resp := &api.GenerateMeetTokenResponse{}
		if proto.Unmarshal(body, resp) == nil {
			return resp
		}
	}
	return &api.GenerateMeetTokenResponse{Token: string(body)}
}

// GetStreamPlayback returns where to publish to (req.Publish) or watch a
// stream channel served by mezon-streaming-server, port of getStreamPlayback
// (mezon-sdk v2.8.63): the WHIP/WHEP/HLS URLs, the bearer token for them and
// its expiry. The server answers 403 when the bot is not a member of the
// channel.
func (a *MezonApi) GetStreamPlayback(bearer string, req *api.GetStreamPlaybackRequest) (*api.GetStreamPlaybackResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("mezon: GetStreamPlayback requires a request body")
	}
	resp := &api.GetStreamPlaybackResponse{}
	if err := a.doProto(bearer, "/mezon.api.Mezon/GetStreamPlayback", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// GenerateCDNSignature generates a CDN signature for a channel, port of
// generateCDNSignature (mezon-sdk v2.8.64).
func (a *MezonApi) GenerateCDNSignature(bearer string, req *api.GenerateCDNSignatureRequest) (*api.GenerateCDNSignatureResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("mezon: GenerateCDNSignature requires a request body")
	}
	resp := &api.GenerateCDNSignatureResponse{}
	if err := a.doProto(bearer, "/mezon.api.Mezon/GenerateCDNSignature", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// PlayMedia posts a play-media request to the streaming server, port of playMedia.
func (a *MezonApi) PlayMedia(bearer string, body map[string]any) (map[string]any, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), a.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://stn.mezon.ai/api/playmedia", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	out := map[string]any{}
	if len(data) > 0 {
		_ = json.Unmarshal(data, &out)
	}
	return out, nil
}

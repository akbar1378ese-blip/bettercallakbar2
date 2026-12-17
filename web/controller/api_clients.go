package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/mhsanaei/3x-ui/v2/web/session"
	"github.com/mhsanaei/3x-ui/v2/xray"

	"github.com/gin-gonic/gin"
)

// APIClientsController exposes the 3x-ui v3 / MirzaBot-compatible client API.
// It lives on /panel/api/clients (same group as the panel's own Clients page)
// and reuses the same account/membership/reseller logic as the web UI.
type APIClientsController struct {
	inboundService service.InboundService
	xrayService    service.XrayService
}

func NewAPIClientsController(g *gin.RouterGroup) *APIClientsController {
	a := &APIClientsController{}
	a.initRouter(g)
	return a
}

func (a *APIClientsController) initRouter(g *gin.RouterGroup) {
	// Reads. The group already carries requirePerm(PermAccessInbounds).
	g.GET("/get/:username", a.getClient)
	g.GET("/traffic/:username", a.getTraffic)

	// Writes mirror the web routes: the same permission bits, and the same
	// account-level ownership check resellers require.
	create := requirePerm(model.PermCreateClient)
	edit := requirePerm(model.PermEditClient)
	del := requirePerm(model.PermDeleteClient)

	g.POST("/add", create, a.addClient)
	g.POST("/update/:username", edit, a.updateClient)
	g.POST("/resetTraffic/:username", edit, a.resetTraffic)
	g.POST("/del/:username", del, a.deleteClient)
	g.POST("/:username/attach", edit, a.attachClient)
}

func (a *APIClientsController) jsonError(c *gin.Context, msg string, err error) {
	// MirzaBot treats success=false as a failure; keep the same 200+Msg shape as
	// the rest of the panel so existing callers behave consistently.
	jsonMsg(c, msg, err)
}

func (a *APIClientsController) badRequest(c *gin.Context, err error) {
	c.JSON(http.StatusBadRequest, gin.H{"success": false, "msg": err.Error()})
}

func usernameParam(c *gin.Context) string {
	return strings.TrimSpace(c.Param("username"))
}

func (a *APIClientsController) callerIsReseller(c *gin.Context) bool {
	user := session.GetLoginUser(c)
	return user != nil && user.IsReseller
}

// resolveAccount finds the account row for an email.
func (a *APIClientsController) resolveAccount(email string) (*model.Account, error) {
	return accountService.GetAccountByEmail(email)
}

// resolveClientEntry returns the live client settings entry for an account,
// preferring a membership inbound. ok=false when no entry can be found.
func (a *APIClientsController) resolveClientEntry(email string, membershipIds []int) (*model.Inbound, map[string]any, int, bool) {
	ids := membershipIds
	if len(ids) == 0 {
		var err error
		ids, err = accountService.InboundIdsForEmail(email)
		if err != nil {
			return nil, nil, 0, false
		}
	}
	for _, id := range ids {
		inbound, err := a.inboundService.GetInbound(id)
		if err != nil || inbound == nil {
			continue
		}
		clients, err := a.inboundService.GetClients(inbound)
		if err != nil {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(email))
		for i := range clients {
			if strings.ToLower(strings.TrimSpace(clients[i].Email)) != key {
				continue
			}
			// Re-read raw map so we preserve protocol-specific fields.
			var root map[string]any
			if err := json.Unmarshal([]byte(inbound.Settings), &root); err != nil {
				continue
			}
			list, _ := root["clients"].([]any)
			for _, item := range list {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				em, _ := m["email"].(string)
				if strings.ToLower(strings.TrimSpace(em)) == key {
					return inbound, m, id, true
				}
			}
			// Fallback: marshal the typed client.
			b, _ := json.Marshal(clients[i])
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			if m != nil {
				return inbound, m, id, true
			}
		}
	}
	return nil, nil, 0, false
}

func (a *APIClientsController) accountClientView(email string) (map[string]any, []int, error) {
	account, err := a.resolveAccount(email)
	if err != nil {
		return nil, nil, err
	}
	membershipIds, err := accountService.InboundIdsForEmail(email)
	if err != nil {
		return nil, nil, err
	}
	_, entry, _, _ := a.resolveClientEntry(email, membershipIds)

	view := map[string]any{}
	if entry != nil {
		for k, v := range entry {
			view[k] = v
		}
	}
	// Ensure required fields exist / are normalized.
	view["email"] = email
	if account != nil {
		view["email"] = account.Email
		view["subId"] = account.SubID
		view["totalGB"] = account.TotalGB
		view["expiryTime"] = account.ExpiryTime
		view["enable"] = account.Enable
		view["reset"] = account.Reset
		view["limitIp"] = account.LimitIP
		view["comment"] = account.Comment
		view["tgId"] = account.TgID
		// Keep credential fields from entry when present; fill from account when absent.
		ensure := func(key, val string) {
			if val == "" {
				return
			}
			if _, ok := view[key]; !ok || view[key] == "" {
				view[key] = val
			}
		}
		ensure("subId", account.SubID)
		// id/password/flow/uuid-like fields are protocol-specific and should come
		// from the live entry; don't invent them here.
		_ = ensure
	}
	if _, ok := view["id"]; !ok {
		// Some MirzaBot flows read obj.client.id (revokeSub sends it back). Prefer
		// uuid/password-like identity from entry; if missing, leave absent.
	}
	// Normalize numeric types that json.Unmarshal made float64 in entry.
	for _, k := range []string{"totalGB", "expiryTime", "tgId"} {
		if v, ok := view[k].(float64); ok {
			view[k] = int64(v)
		}
	}
	for _, k := range []string{"limitIp", "reset"} {
		if v, ok := view[k].(float64); ok {
			view[k] = int(v)
		}
	}
	view["inboundIds"] = membershipIds
	return view, membershipIds, nil
}

func (a *APIClientsController) canSeeAccount(c *gin.Context, email string, membershipIds []int) bool {
	user := session.GetLoginUser(c)
	if user == nil {
		return false
	}
	if user.IsSuperAdmin {
		return true
	}
	if user.IsReseller {
		owns, err := resellerService.OwnsClientEmail(email, user.Id)
		return err == nil && owns
	}
	ok, err := accessService.CanAccessClientEmail(email, user.Id)
	if err == nil && ok {
		return true
	}
	// Fallback: visible if caller has access to any membership inbound.
	for _, id := range membershipIds {
		can, err := accessService.CanAccessInbound(id, user.Id)
		if err == nil && can {
			return true
		}
	}
	// If no memberships, an admin cannot see an unserved account (matches UI).
	return false
}

func (a *APIClientsController) requireClientVisible(c *gin.Context, email string) ([]int, bool) {
	ids, err := accountService.InboundIdsForEmail(email)
	if err != nil {
		a.jsonError(c, "failed to load account", err)
		return nil, false
	}
	if !a.canSeeAccount(c, email, ids) {
		// Hide existence like other routes do.
		jsonMsg(c, I18nWeb(c, "pages.inbounds.notFound"), fmt.Errorf("not found"))
		return nil, false
	}
	return ids, true
}

// GET /panel/api/clients/get/:username
func (a *APIClientsController) getClient(c *gin.Context) {
	email := usernameParam(c)
	if email == "" {
		a.badRequest(c, fmt.Errorf("username is required"))
		return
	}
	membershipIds, err := accountService.InboundIdsForEmail(email)
	if err != nil {
		a.jsonError(c, "failed to load client", err)
		return
	}
	account, _ := a.resolveAccount(email)
	if account == nil && len(membershipIds) == 0 {
		// Maybe exists only as traffic/inbound client; try to resolve via inbound service.
		_, _, err := a.inboundService.GetClientByEmail(email)
		if err != nil {
			jsonMsg(c, "client not found", fmt.Errorf("not found"))
			return
		}
	}
	if !a.canSeeAccount(c, email, membershipIds) {
		jsonMsg(c, "client not found", fmt.Errorf("not found"))
		return
	}
	client, ids, err := a.accountClientView(email)
	if err != nil {
		a.jsonError(c, "failed to load client", err)
		return
	}
	// If account did not exist but client entry did, membershipIds may be empty; keep ids.
	_ = ids
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"msg":     "",
		"obj": gin.H{
			"client":     client,
			"inboundIds": membershipIds,
		},
	})
}

// GET /panel/api/clients/traffic/:username
func (a *APIClientsController) getTraffic(c *gin.Context) {
	email := usernameParam(c)
	if email == "" {
		a.badRequest(c, fmt.Errorf("username is required"))
		return
	}
	membershipIds, _ := accountService.InboundIdsForEmail(email)
	if !a.canSeeAccount(c, email, membershipIds) {
		jsonMsg(c, "client not found", fmt.Errorf("not found"))
		return
	}
	// Read traffic row directly to avoid GetClientTrafficByEmail's inbound-coupling.
	var traffic xray.ClientTraffic
	err := database.GetDB().Where("LOWER(TRIM(email)) = ?", strings.ToLower(strings.TrimSpace(email))).First(&traffic).Error
	if err != nil {
		// No row yet but account may exist; return zeros.
		c.JSON(http.StatusOK, gin.H{"success": true, "msg": "", "obj": gin.H{"up": 0, "down": 0, "lastOnline": 0}})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"msg":     "",
		"obj": gin.H{
			"up":         traffic.Up,
			"down":       traffic.Down,
			"lastOnline": traffic.LastOnline,
		},
	})
}

type apiAddClientRequest struct {
	InboundIds []int          `json:"inboundIds"`
	Client     map[string]any `json:"client"`
}

func (a *APIClientsController) parseAddRequest(c *gin.Context) (*apiAddClientRequest, error) {
	body, err := c.GetRawData()
	if err != nil {
		return nil, err
	}
	req := &apiAddClientRequest{}
	if err := json.Unmarshal(body, req); err != nil {
		return nil, err
	}
	// Some clients may send form-encoded JSON string; tolerate empty client.
	if req.Client == nil {
		// Maybe the whole body is the client (legacy-ish)? not expected, but safe.
		var flat map[string]any
		if err2 := json.Unmarshal(body, &flat); err2 == nil {
			if _, ok := flat["email"]; ok {
				req.Client = flat
			}
		}
	}
	if req.Client == nil {
		return nil, fmt.Errorf("client payload is required")
	}
	// Normalize inboundIds from float64 if they came through generic decode.
	if len(req.InboundIds) == 0 {
		if raw, ok := req.Client["inboundIds"]; ok {
			req.InboundIds = toIntSlice(raw)
		}
		// also top-level generic
		var top map[string]any
		if err := json.Unmarshal(body, &top); err == nil {
			if raw, ok := top["inboundIds"]; ok && len(req.InboundIds) == 0 {
				req.InboundIds = toIntSlice(raw)
			}
		}
	}
	return req, nil
}

func toIntSlice(v any) []int {
	out := []int{}
	switch arr := v.(type) {
	case []any:
		for _, it := range arr {
			switch n := it.(type) {
			case float64:
				if int(n) > 0 {
					out = append(out, int(n))
				}
			case string:
				if i, err := strconv.Atoi(strings.TrimSpace(n)); err == nil && i > 0 {
					out = append(out, i)
				}
			}
		}
	case []int:
		for _, n := range arr {
			if n > 0 {
				out = append(out, n)
			}
		}
	}
	return out
}

func uniquePositiveInts(ids []int) []int {
	seen := map[int]bool{}
	out := []int{}
	for _, id := range ids {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func (a *APIClientsController) resolveInboundIDs(ids []int) ([]*model.Inbound, error) {
	out := make([]*model.Inbound, 0, len(ids))
	for _, id := range ids {
		inbound, err := a.inboundService.GetInbound(id)
		if err != nil {
			return nil, err
		}
		if inbound == nil {
			return nil, fmt.Errorf("inbound %d not found", id)
		}
		out = append(out, inbound)
	}
	return out, nil
}

func (a *APIClientsController) callerOwnsInbounds(c *gin.Context, ids []int) bool {
	return (&InboundController{}).callerOwnsInbounds(c, ids)
}

func (a *APIClientsController) callerMayLeaveAccountUnserved(c *gin.Context) bool {
	return (&InboundController{}).callerMayLeaveAccountUnserved(c)
}

func (a *APIClientsController) ensureResellerCanTouch(c *gin.Context, email string) bool {
	return (&InboundController{}).callerMayTouchClient(c, email)
}

func normalizeClientEntry(entry map[string]any) map[string]any {
	if entry == nil {
		return map[string]any{}
	}
	out := map[string]any{}
	for k, v := range entry {
		out[k] = v
	}
	// coerce common numeric fields from float64
	if v, ok := out["totalGB"].(float64); ok {
		out["totalGB"] = int64(v)
	}
	if v, ok := out["expiryTime"].(float64); ok {
		out["expiryTime"] = int64(v)
	}
	if v, ok := out["tgId"].(float64); ok {
		out["tgId"] = int64(v)
	}
	if v, ok := out["limitIp"].(float64); ok {
		out["limitIp"] = int(v)
	}
	if v, ok := out["reset"].(float64); ok {
		out["reset"] = int(v)
	}
	return out
}

// POST /panel/api/clients/add
func (a *APIClientsController) addClient(c *gin.Context) {
	req, err := a.parseAddRequest(c)
	if err != nil {
		a.badRequest(c, err)
		return
	}
	entry := normalizeClientEntry(req.Client)
	email, _ := entry["email"].(string)
	email = strings.TrimSpace(email)
	entry["email"] = email
	if err := service.ValidateClientEmail(email); err != nil {
		a.jsonError(c, "invalid email", err)
		return
	}
	if subId, ok := entry["subId"].(string); ok {
		if err := service.ValidateClientSubID(subId); err != nil {
			a.jsonError(c, "invalid subId", err)
			return
		}
	}

	membershipIds := uniquePositiveInts(req.InboundIds)
	if len(membershipIds) == 0 && !a.callerMayLeaveAccountUnserved(c) {
		jsonMsg(c, "no inbound selected", fmt.Errorf("at least one inbound is required"))
		return
	}
	if !a.callerOwnsInbounds(c, membershipIds) {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.notFound"), fmt.Errorf("not found"))
		return
	}
	inbounds, err := a.resolveInboundIDs(membershipIds)
	if err != nil {
		a.jsonError(c, "invalid inbound", err)
		return
	}
	if err := accountService.ValidateMembershipSet(inbounds); err != nil {
		a.jsonError(c, "invalid membership set", err)
		return
	}
	for _, id := range membershipIds {
		if refused := a.inboundService.AdmitAccount(id, email); refused != nil {
			a.jsonError(c, "cannot place account on inbound", refused)
			return
		}
	}

	// Reject duplicates clearly.
	if existing, _ := a.resolveAccount(email); existing != nil {
		jsonMsg(c, "client already exists", fmt.Errorf("duplicate email"))
		return
	}
	var traffic xray.ClientTraffic
	if err := database.GetDB().Where("LOWER(TRIM(email)) = ?", strings.ToLower(email)).First(&traffic).Error; err == nil {
		jsonMsg(c, "client already exists", fmt.Errorf("duplicate email"))
		return
	}

	// Reseller pricing/reservation uses the same payload shape as the web route.
	// Build a synthetic inbound payload with settings.clients[0]=entry.
	settingsBytes, _ := json.Marshal(map[string]any{"clients": []any{entry}})
	payload := &model.Inbound{Id: 0, Settings: string(settingsBytes)}
	if len(membershipIds) > 0 {
		payload.Id = membershipIds[0]
	}
	ticket, err := resellerService.PrepareClientCreate(session.GetLoginUser(c), payload)
	if err != nil {
		a.jsonError(c, "reservation failed", err)
		return
	}
	// Apply possibly adjusted values from reseller logic.
	adjustedEntry := entry
	var adjustedRoot map[string]any
	if err := json.Unmarshal([]byte(payload.Settings), &adjustedRoot); err == nil {
		if clients, ok := adjustedRoot["clients"].([]any); ok && len(clients) == 1 {
			if m, ok := clients[0].(map[string]any); ok {
				adjustedEntry = normalizeClientEntry(m)
			}
		}
	}

	if _, err := accountService.SaveAccountWithoutInbound(adjustedEntry); err != nil {
		if rerr := resellerService.Rollback(ticket); rerr != nil {
			logger.Warning("rolling back reseller ticket after failed API add:", rerr)
		}
		a.jsonError(c, "failed to save account", err)
		return
	}
	previous, _ := accountService.InboundIdsForEmail(email)
	projected, err := accountService.ApplyMembershipsFrom(email, 0, membershipIds, previous, true)
	if err != nil {
		_ = accountService.DeleteAccountWithoutInbound(email)
		if rerr := resellerService.Rollback(ticket); rerr != nil {
			logger.Warning("rolling back reseller ticket after failed API membership apply:", rerr)
		}
		a.jsonError(c, "failed to apply memberships", err)
		return
	}

	a.reconcileForInbounds(unionInboundIds(membershipIds, projected), true)

	client, ids, _ := a.accountClientView(email)
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"msg":     "client added",
		"obj": gin.H{
			"client":     client,
			"inboundIds": ids,
		},
	})
}

func (a *APIClientsController) buildUpdatedEntry(oldEmail string, existingEntry map[string]any, body map[string]any) (map[string]any, string, error) {
	entry := map[string]any{}
	for k, v := range existingEntry {
		entry[k] = v
	}
	// Overlay allowed/simple fields from body. Ignore inboundIds/control fields.
	allowed := map[string]bool{
		"email": true, "totalGB": true, "expiryTime": true, "enable": true,
		"subId": true, "limitIp": true, "comment": true, "tgId": true,
		"reset": true, "flow": true, "id": true, "password": true,
		"security": true, "method": true, "username": true,
		"limitHwid": true, "group": true, "speedLimitDown": true, "speedLimitUp": true,
		"userLimitOverride": true, "externalProxy": true,
	}
	for k, v := range body {
		if !allowed[k] {
			continue
		}
		entry[k] = v
	}
	entry = normalizeClientEntry(entry)
	newEmail, _ := entry["email"].(string)
	newEmail = strings.TrimSpace(newEmail)
	if newEmail == "" {
		newEmail = oldEmail
		entry["email"] = oldEmail
	} else {
		entry["email"] = newEmail
	}
	if err := service.ValidateClientEmail(newEmail); err != nil {
		return nil, "", err
	}
	if subId, ok := entry["subId"].(string); ok {
		if err := service.ValidateClientSubID(subId); err != nil {
			return nil, "", err
		}
	}
	// Ensure required identity field exists; keep old one.
	if _, ok := entry["email"]; !ok || entry["email"] == "" {
		entry["email"] = oldEmail
	}
	return entry, newEmail, nil
}

// POST /panel/api/clients/update/:username
func (a *APIClientsController) updateClient(c *gin.Context) {
	oldEmail := usernameParam(c)
	if oldEmail == "" {
		a.badRequest(c, fmt.Errorf("username is required"))
		return
	}
	bodyBytes, err := c.GetRawData()
	if err != nil {
		a.badRequest(c, err)
		return
	}
	body := map[string]any{}
	if err := json.Unmarshal(bodyBytes, &body); err != nil {
		a.badRequest(c, err)
		return
	}

	membershipIds, ok := a.requireClientVisible(c, oldEmail)
	if !ok {
		return
	}
	account, err := a.resolveAccount(oldEmail)
	if err != nil {
		a.jsonError(c, "failed to load account", err)
		return
	}
	if account == nil {
		jsonMsg(c, "client not found", fmt.Errorf("not found"))
		return
	}
	if !a.ensureResellerCanTouch(c, oldEmail) {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.notFound"), fmt.Errorf("not found"))
		return
	}

	_, existingEntry, anchorId, found := a.resolveClientEntry(oldEmail, membershipIds)
	if !found {
		// Build minimal entry from account.
		existingEntry = map[string]any{
			"email":      account.Email,
			"subId":      account.SubID,
			"totalGB":    account.TotalGB,
			"expiryTime": account.ExpiryTime,
			"enable":     account.Enable,
			"reset":      account.Reset,
			"limitIp":    account.LimitIP,
			"comment":    account.Comment,
			"tgId":       account.TgID,
		}
		if len(membershipIds) > 0 {
			anchorId = membershipIds[0]
		}
	}

	entry, newEmail, err := a.buildUpdatedEntry(oldEmail, existingEntry, body)
	if err != nil {
		a.jsonError(c, "invalid client payload", err)
		return
	}

	// Optional membership change via inboundIds in body.
	explicitMemberships := false
	requestedMemberships := membershipIds
	if raw, has := body["inboundIds"]; has {
		explicitMemberships = true
		requestedMemberships = uniquePositiveInts(toIntSlice(raw))
		if len(requestedMemberships) == 0 && !a.callerMayLeaveAccountUnserved(c) {
			jsonMsg(c, "no inbound selected", fmt.Errorf("at least one inbound is required"))
			return
		}
		if !a.callerOwnsInbounds(c, requestedMemberships) {
			jsonMsg(c, I18nWeb(c, "pages.inbounds.notFound"), fmt.Errorf("not found"))
			return
		}
		inbounds, err := a.resolveInboundIDs(requestedMemberships)
		if err != nil {
			a.jsonError(c, "invalid inbound", err)
			return
		}
		if err := accountService.ValidateMembershipSet(inbounds); err != nil {
			a.jsonError(c, "invalid membership set", err)
			return
		}
		for _, id := range requestedMemberships {
			if refused := a.inboundService.AdmitAccount(id, newEmail); refused != nil {
				a.jsonError(c, "cannot place account on inbound", refused)
				return
			}
		}
	}

	// Prevent rename collision.
	if !strings.EqualFold(oldEmail, newEmail) {
		if other, _ := a.resolveAccount(newEmail); other != nil {
			jsonMsg(c, "client already exists", fmt.Errorf("duplicate email"))
			return
		}
		var traffic xray.ClientTraffic
		if err := database.GetDB().Where("LOWER(TRIM(email)) = ?", strings.ToLower(newEmail)).First(&traffic).Error; err == nil {
			// same account? no, different key
			if !strings.EqualFold(oldEmail, newEmail) {
				jsonMsg(c, "client already exists", fmt.Errorf("duplicate email"))
				return
			}
		}
	}

	// Reseller price/update.
	settingsBytes, _ := json.Marshal(map[string]any{"clients": []any{entry}})
	payload := &model.Inbound{Id: anchorId, Settings: string(settingsBytes)}
	if payload.Id == 0 && len(membershipIds) > 0 {
		payload.Id = membershipIds[0]
	}
	// Use stored client identity for reseller ticket lookup.
	clientIdForTicket := oldEmail
	if existingEntry != nil {
		if v, ok := existingEntry["id"].(string); ok && v != "" {
			clientIdForTicket = v
		} else if v, ok := existingEntry["password"].(string); ok && v != "" {
			// not always identity, but PrepareClientUpdate resolves by scanning; email fallback below
			_ = v
		}
	}
	// Better: resolve actual identity used by the inbound protocol.
	if payload.Id > 0 {
		if inbound, err := a.inboundService.GetInbound(payload.Id); err == nil && inbound != nil {
			if id := a.clientIdentityOnInbound(inbound, oldEmail); id != "" {
				clientIdForTicket = id
			}
		}
	}
	ticket, err := resellerService.PrepareClientUpdate(session.GetLoginUser(c), payload, clientIdForTicket)
	if err != nil {
		// Some API updates may not map to reseller identity cleanly; only fail hard for resellers.
		if a.callerIsReseller(c) {
			a.jsonError(c, "reservation failed", err)
			return
		}
		ticket = service.ChargeTicket{}
	}
	var adjustedRoot map[string]any
	if err := json.Unmarshal([]byte(payload.Settings), &adjustedRoot); err == nil {
		if clients, ok := adjustedRoot["clients"].([]any); ok && len(clients) == 1 {
			if m, ok := clients[0].(map[string]any); ok {
				entry = normalizeClientEntry(m)
				if ne, _ := entry["email"].(string); strings.TrimSpace(ne) == "" {
					entry["email"] = newEmail
				} else {
					newEmail = strings.TrimSpace(ne)
				}
			}
		}
	}

	// Carry the account across a rename BEFORE saving the edited entry: the save
	// looks the account and its counter row up by email, so writing the new email
	// first would mint a second account and strand the old one and its memberships.
	var renamed []int
	if oldEmail != newEmail {
		var rerr error
		renamed, rerr = a.renameClientIdentity(oldEmail, newEmail)
		if rerr != nil {
			if ticket.Active {
				_ = resellerService.Rollback(ticket)
			}
			a.jsonError(c, "failed to rename client", rerr)
			return
		}
		if ticket.Active {
			if rerr := resellerService.RenameClient(oldEmail, newEmail); rerr != nil {
				logger.Warning("API rename reseller ownership failed:", rerr)
			}
		}
	}

	if _, err := accountService.SaveAccountWithoutInbound(entry); err != nil {
		if oldEmail != newEmail {
			a.rollbackClientRename(oldEmail, newEmail)
			if ticket.Active {
				_ = resellerService.RenameClient(newEmail, oldEmail)
			}
		}
		if ticket.Active {
			_ = resellerService.Rollback(ticket)
		}
		a.jsonError(c, "failed to save account", err)
		return
	}

	targetEmail := newEmail
	previous, _ := accountService.InboundIdsForEmail(targetEmail)
	var removable []int
	if explicitMemberships {
		wantedSet := make(map[int]bool, len(requestedMemberships))
		for _, id := range requestedMemberships {
			wantedSet[id] = true
		}
		for _, id := range previous {
			if wantedSet[id] {
				continue
			}
			if a.callerOwnsInbounds(c, []int{id}) {
				removable = append(removable, id)
			}
		}
	}
	// Anchor 0: this path writes the account row directly, not an inbound's
	// settings blob, so there is nothing for the mirror to read back out.
	projected, err := accountService.ApplyMembershipsFrom(targetEmail, 0, requestedMemberships, removable, explicitMemberships)
	if err != nil {
		if ticket.Active {
			_ = resellerService.Rollback(ticket)
		}
		a.jsonError(c, "failed to apply memberships", err)
		return
	}

	a.reconcileForInbounds(unionInboundIds(unionInboundIds(requestedMemberships, previous), unionInboundIds(projected, renamed)), true)

	client, ids, _ := a.accountClientView(targetEmail)
	c.JSON(http.StatusOK, gin.H{"success": true, "msg": "client updated", "obj": gin.H{"client": client, "inboundIds": ids}})
}

// renameClientIdentity moves every row keyed on the old email to the new one:
// the counter row, the IP bindings, the account row and every inbound settings
// entry that carries the account.
func (a *APIClientsController) renameClientIdentity(oldEmail, newEmail string) ([]int, error) {
	db := database.GetDB()
	oldKey := strings.ToLower(strings.TrimSpace(oldEmail))
	if err := db.Model(xray.ClientTraffic{}).
		Where("LOWER(TRIM(email)) = ?", oldKey).
		Update("email", newEmail).Error; err != nil {
		return nil, err
	}
	if err := a.inboundService.UpdateClientIPs(db, oldEmail, newEmail); err != nil {
		_ = db.Model(xray.ClientTraffic{}).
			Where("LOWER(TRIM(email)) = ?", strings.ToLower(strings.TrimSpace(newEmail))).
			Update("email", oldEmail).Error
		return nil, err
	}
	touched, err := accountService.RenameAccount(oldEmail, newEmail)
	if err != nil {
		_ = a.inboundService.UpdateClientIPs(db, newEmail, oldEmail)
		_ = db.Model(xray.ClientTraffic{}).
			Where("LOWER(TRIM(email)) = ?", strings.ToLower(strings.TrimSpace(newEmail))).
			Update("email", oldEmail).Error
		return nil, err
	}
	return touched, nil
}

func (a *APIClientsController) rollbackClientRename(oldEmail, newEmail string) {
	db := database.GetDB()
	_ = db.Model(xray.ClientTraffic{}).
		Where("LOWER(TRIM(email)) = ?", strings.ToLower(strings.TrimSpace(newEmail))).
		Update("email", oldEmail).Error
	if err := a.inboundService.UpdateClientIPs(db, newEmail, oldEmail); err != nil {
		logger.Warning("rolling back client IP rename failed:", err)
	}
	if _, err := accountService.RenameAccount(newEmail, oldEmail); err != nil {
		logger.Warning("rolling back client account rename failed:", err)
	}
}

func (a *APIClientsController) clientIdentityOnInbound(inbound *model.Inbound, email string) string {
	if inbound == nil {
		return ""
	}
	clients, err := a.inboundService.GetClients(inbound)
	if err != nil {
		return ""
	}
	key := strings.ToLower(strings.TrimSpace(email))
	for _, client := range clients {
		if strings.ToLower(strings.TrimSpace(client.Email)) != key {
			continue
		}
		switch inbound.Protocol {
		case model.Trojan, model.L2TP, model.PPTP, model.OPENVPN, model.OPENCONNECT, model.SSTP, model.IKEV2, model.ANYTLS, model.NAIVE:
			return client.Password
		case model.Shadowsocks:
			return client.Email
		case model.Hysteria, model.Hysteria2:
			return client.Auth
		default:
			return client.ID
		}
	}
	return ""
}

func (a *APIClientsController) reconcileForInbounds(inboundIds []int, needRestart bool) {
	(&InboundController{}).reconcileForInbounds(inboundIds, needRestart)
}

// POST /panel/api/clients/resetTraffic/:username
func (a *APIClientsController) resetTraffic(c *gin.Context) {
	email := usernameParam(c)
	if email == "" {
		a.badRequest(c, fmt.Errorf("username is required"))
		return
	}
	membershipIds, ok := a.requireClientVisible(c, email)
	if !ok {
		return
	}
	if !a.ensureResellerCanTouch(c, email) {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.notFound"), fmt.Errorf("not found"))
		return
	}

	ticket, err := resellerService.PrepareClientReset(session.GetLoginUser(c), email)
	if err != nil {
		a.jsonError(c, "reset not allowed", err)
		return
	}

	// Read the row directly: the legacy ResetClientTraffic resolves it through one
	// inbound and fails for accounts on several inbounds or on none.
	var traffic xray.ClientTraffic
	err = database.GetDB().
		Where("LOWER(TRIM(email)) = ?", strings.ToLower(strings.TrimSpace(email))).
		First(&traffic).Error
	if err != nil {
		if ticket.Active {
			_ = resellerService.Rollback(ticket)
		}
		a.jsonError(c, "failed to reset traffic", err)
		return
	}
	wasDisabled := !traffic.Enable
	if err := a.inboundService.ResetClientTrafficByEmail(traffic.Email); err != nil {
		if ticket.Active {
			_ = resellerService.Rollback(ticket)
		}
		a.jsonError(c, "failed to reset traffic", err)
		return
	}
	// A re-enabled account that was switched off has to be pushed back into the
	// running core; the daemon hooks regenerate every VPN protocol's config.
	a.reconcileForInbounds(membershipIds, wasDisabled)

	c.JSON(http.StatusOK, gin.H{"success": true, "msg": "traffic reset", "obj": nil})
}

// POST /panel/api/clients/del/:username
func (a *APIClientsController) deleteClient(c *gin.Context) {
	email := usernameParam(c)
	if email == "" {
		a.badRequest(c, fmt.Errorf("username is required"))
		return
	}
	membershipIds, ok := a.requireClientVisible(c, email)
	if !ok {
		return
	}
	if !a.ensureResellerCanTouch(c, email) {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.notFound"), fmt.Errorf("not found"))
		return
	}

	used, usedKnown := (&InboundController{}).usageBeforeDelete(email)
	needRestart := false
	if len(membershipIds) == 0 {
		if err := accountService.DeleteAccountWithoutInbound(email); err != nil {
			a.jsonError(c, "failed to delete client", err)
			return
		}
	} else {
		for _, inboundId := range membershipIds {
			nr, err := a.inboundService.DelInboundClientByEmail(inboundId, email)
			if err != nil {
				// if already gone from this inbound, continue
				logger.Warning("API delete client from inbound failed:", inboundId, email, err)
				continue
			}
			if nr {
				needRestart = true
			}
			_ = accountService.SyncInboundAccounts(database.GetDB(), inboundId)
		}
		// Ensure account row is gone if no memberships remain.
		remaining, _ := accountService.InboundIdsForEmail(email)
		if len(remaining) == 0 {
			_ = accountService.DeleteAccountWithoutInbound(email)
		}
	}
	(&InboundController{}).refundDeletedClient(email, used, usedKnown)
	a.reconcileForInbounds(membershipIds, needRestart)

	c.JSON(http.StatusOK, gin.H{"success": true, "msg": "client deleted", "obj": nil})
}

// POST /panel/api/clients/:username/attach
func (a *APIClientsController) attachClient(c *gin.Context) {
	email := usernameParam(c)
	if email == "" {
		a.badRequest(c, fmt.Errorf("username is required"))
		return
	}
	bodyBytes, err := c.GetRawData()
	if err != nil {
		a.badRequest(c, err)
		return
	}
	body := map[string]any{}
	_ = json.Unmarshal(bodyBytes, &body)

	membershipIds, ok := a.requireClientVisible(c, email)
	if !ok {
		return
	}
	if !a.ensureResellerCanTouch(c, email) {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.notFound"), fmt.Errorf("not found"))
		return
	}

	raw, has := body["inboundIds"]
	if !has {
		a.badRequest(c, fmt.Errorf("inboundIds is required"))
		return
	}
	requested := uniquePositiveInts(toIntSlice(raw))
	if len(requested) == 0 && !a.callerMayLeaveAccountUnserved(c) {
		jsonMsg(c, "no inbound selected", fmt.Errorf("at least one inbound is required"))
		return
	}
	if !a.callerOwnsInbounds(c, requested) {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.notFound"), fmt.Errorf("not found"))
		return
	}
	inbounds, err := a.resolveInboundIDs(requested)
	if err != nil {
		a.jsonError(c, "invalid inbound", err)
		return
	}
	if err := accountService.ValidateMembershipSet(inbounds); err != nil {
		a.jsonError(c, "invalid membership set", err)
		return
	}
	for _, id := range requested {
		if refused := a.inboundService.AdmitAccount(id, email); refused != nil {
			a.jsonError(c, "cannot place account on inbound", refused)
			return
		}
	}

	previous := membershipIds
	removable := []int{}
	for _, id := range previous {
		if a.callerOwnsInbounds(c, []int{id}) {
			removable = append(removable, id)
		}
	}
	projected, err := accountService.ApplyMembershipsFrom(email, 0, requested, removable, true)
	if err != nil {
		a.jsonError(c, "failed to attach client", err)
		return
	}
	a.reconcileForInbounds(unionInboundIds(unionInboundIds(requested, previous), projected), true)
	c.JSON(http.StatusOK, gin.H{"success": true, "msg": "client attached", "obj": gin.H{"inboundIds": requested}})
}

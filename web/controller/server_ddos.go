package controller

import (
	"errors"

	"github.com/mhsanaei/3x-ui/v2/web/service"

	"github.com/gin-gonic/gin"
)

// ddosBlockRequest is a manual block request; Minutes=0 means use the configured default.
type ddosBlockRequest struct {
	IP      string `json:"ip" form:"ip"`
	Minutes int    `json:"minutes" form:"minutes"`
}

// ddosUnblockRequest is an unblock request.
type ddosUnblockRequest struct {
	IP string `json:"ip" form:"ip"`
}

// ddosStatus returns the DDoS guard configuration, blocked list and latest
// attacker snapshot. Super-admin only (see the route comment in server.go).
func (a *ServerController) ddosStatus(c *gin.Context) {
	jsonObj(c, a.ddosService.GetStatus(), nil)
}

// ddosConfig updates the enable / auto-block / threshold / duration settings.
// Every field is optional; omitted fields keep their current value.
func (a *ServerController) ddosConfig(c *gin.Context) {
	var req service.DDoSUpdateRequest
	if err := c.ShouldBind(&req); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.index.ddos.saveFailed"), err)
		return
	}
	if req.Enable == nil && req.AutoBlock == nil && req.Threshold == nil && req.BlockMinutes == nil {
		jsonMsg(c, I18nWeb(c, "pages.index.ddos.saveFailed"), errors.New("no settings provided"))
		return
	}
	st, err := a.ddosService.UpdateConfig(req)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.index.ddos.saveFailed"), err)
		return
	}
	jsonMsgObj(c, I18nWeb(c, "pages.index.ddos.saved"), st, nil)
}

// ddosBlock manually blocks one IP address for a limited time.
func (a *ServerController) ddosBlock(c *gin.Context) {
	var req ddosBlockRequest
	if err := c.ShouldBind(&req); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.index.ddos.blockFailed"), err)
		return
	}
	if err := a.ddosService.Block(req.IP, req.Minutes); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.index.ddos.blockFailed"), err)
		return
	}
	jsonMsgObj(c, I18nWeb(c, "pages.index.ddos.blockOk"), a.ddosService.GetStatus(), nil)
}

// ddosUnblock removes a manual or automatic block immediately.
func (a *ServerController) ddosUnblock(c *gin.Context) {
	var req ddosUnblockRequest
	if err := c.ShouldBind(&req); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.index.ddos.unblockFailed"), err)
		return
	}
	if err := a.ddosService.Unblock(req.IP); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.index.ddos.unblockFailed"), err)
		return
	}
	jsonMsgObj(c, I18nWeb(c, "pages.index.ddos.unblockOk"), a.ddosService.GetStatus(), nil)
}

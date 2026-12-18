package controller

import (
	"errors"

	"github.com/gin-gonic/gin"
)

// swapRequest carries the desired managed swap size in MB. 0 means "turn swap off".
type swapRequest struct {
	SizeMB *int `form:"sizeMB" json:"sizeMB"`
}

// swapStatus reports the host's current swap picture. Read-only; it sits behind
// the group's PermPanelSettings gate.
func (a *SettingController) swapStatus(c *gin.Context) {
	jsonObj(c, a.swapService.Status(), nil)
}

// applySwap resizes (or disables) the managed swap file. Super-admin only: it
// writes files as root and toggles host swap.
func (a *SettingController) applySwap(c *gin.Context) {
	var req swapRequest
	if err := c.ShouldBind(&req); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.settings.swap.failed"), err)
		return
	}
	if req.SizeMB == nil {
		jsonMsg(c, I18nWeb(c, "pages.settings.swap.failed"), errors.New("sizeMB is required (0 turns swap off)"))
		return
	}
	if err := a.swapService.Apply(*req.SizeMB); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.settings.swap.failed"), err)
		return
	}
	jsonMsgObj(c, I18nWeb(c, "pages.settings.swap.applied"), a.swapService.Status(), nil)
}

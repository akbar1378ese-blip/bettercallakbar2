package controller

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/service"

	"github.com/gin-gonic/gin"
)

var errInvalidSpeedSize = errors.New("invalid speed test size")

// NodeAPIController is the panel-to-panel node endpoint group (/panel/node-api).
// It is authenticated by the panel's node API key in `X-Node-Key` or
// `Authorization: Bearer`, not by admin session or API token, and every handler
// answers in the panel's standard {success,msg,obj} envelope. The group lives
// outside /panel/api because a master panel calls it without any user session.
type NodeAPIController struct {
	BaseController

	nodeService service.NodeService
}

// NewNodeAPIController registers the key-authenticated node endpoints under the
// root router group (which already carries the panel base path).
func NewNodeAPIController(g *gin.RouterGroup) *NodeAPIController {
	a := &NodeAPIController{}
	a.initRouter(g)
	return a
}

func (a *NodeAPIController) checkNodeKey(c *gin.Context) {
	key := strings.TrimSpace(c.GetHeader("X-Node-Key"))
	if key == "" {
		if header := strings.TrimSpace(c.GetHeader("Authorization")); header != "" {
			parts := strings.SplitN(header, " ", 2)
			if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
				key = strings.TrimSpace(parts[1])
			}
		}
	}
	if !a.nodeService.VerifyNodeAPIKey(key) {
		pureJsonMsg(c, http.StatusUnauthorized, false, "invalid node API key")
		c.Abort()
		return
	}
	c.Next()
}

func (a *NodeAPIController) initRouter(g *gin.RouterGroup) {
	api := g.Group("/panel/node-api")
	api.Use(a.checkNodeKey)

	api.GET("/info", a.info)
	api.GET("/ping", a.ping)
	api.POST("/restart/xray", a.restartXray)
	api.POST("/restart/panel", a.restartPanel)
	api.GET("/inbounds/export", a.exportInbounds)
	api.POST("/inbounds/import", a.importInbounds)
	api.POST("/speed/upload", a.speedUpload)
	api.GET("/speed/download", a.speedDownload)
}

func (a *NodeAPIController) info(c *gin.Context) {
	jsonObj(c, a.nodeService.LocalNodeStatus(), nil)
}

func (a *NodeAPIController) ping(c *gin.Context) {
	jsonObj(c, gin.H{"ok": true, "time": time.Now().UnixMilli()}, nil)
}

func (a *NodeAPIController) restartXray(c *gin.Context) {
	var xrayService service.XrayService
	if err := xrayService.RestartXray(true); err != nil {
		jsonMsg(c, "restart xray", err)
		return
	}
	jsonMsg(c, "xray restarted", nil)
}

func (a *NodeAPIController) restartPanel(c *gin.Context) {
	var panelService service.PanelService
	// Delay so this response reaches the master before SIGHUP restarts the servers.
	if err := panelService.RestartPanel(700 * time.Millisecond); err != nil {
		jsonMsg(c, "restart panel", err)
		return
	}
	jsonMsg(c, "panel is restarting", nil)
}

func (a *NodeAPIController) exportInbounds(c *gin.Context) {
	items, err := a.nodeService.ExportInbounds(nil)
	if err != nil {
		jsonMsg(c, "export inbounds", err)
		return
	}
	jsonObj(c, items, nil)
}

func (a *NodeAPIController) importInbounds(c *gin.Context) {
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 16<<20))
	if err != nil {
		jsonMsg(c, "import inbounds", err)
		return
	}
	var items []model.Inbound
	if err := json.Unmarshal(raw, &items); err != nil {
		jsonMsg(c, "import inbounds", err)
		return
	}
	res, err := a.nodeService.ApplyInboundSync(items)
	if err != nil {
		jsonMsg(c, "import inbounds", err)
		return
	}
	jsonMsgObj(c, "inbounds synced", res, nil)
}

// speedUpload drains a bounded request body and reports how many bytes arrived.
func (a *NodeAPIController) speedUpload(c *gin.Context) {
	limit := int64(service.MaxNodeSpeedBytes) + (1 << 20)
	n, err := io.Copy(io.Discard, io.LimitReader(c.Request.Body, limit))
	if err != nil {
		jsonMsg(c, "speed upload", err)
		return
	}
	jsonObj(c, gin.H{"bytes": n}, nil)
}

// speedDownload streams the requested number of zero bytes; bytes are capped at
// MaxNodeSpeedBytes so a master cannot ask the panel to generate unbounded
// traffic, and the body is written in fixed chunks with a flush per chunk so the
// measurement reflects the network rather than buffering.
func (a *NodeAPIController) speedDownload(c *gin.Context) {
	n, err := strconv.ParseInt(c.DefaultQuery("bytes", strconv.Itoa(service.DefaultNodeSpeedBytes)), 10, 64)
	if err != nil || n <= 0 {
		jsonMsg(c, "speed download", errInvalidSpeedSize)
		return
	}
	if n > service.MaxNodeSpeedBytes {
		n = service.MaxNodeSpeedBytes
	}
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Length", strconv.FormatInt(n, 10))
	c.Status(http.StatusOK)
	buf := make([]byte, 64*1024)
	remaining := n
	for remaining > 0 {
		chunk := int64(len(buf))
		if chunk > remaining {
			chunk = remaining
		}
		written, werr := c.Writer.Write(buf[:chunk])
		if werr != nil {
			return
		}
		remaining -= int64(written)
		c.Writer.Flush()
	}
}

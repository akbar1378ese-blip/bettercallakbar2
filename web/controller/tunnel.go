package controller

import (
	"net"
	"strconv"

	"github.com/mhsanaei/3x-ui/v2/web/service"

	"github.com/gin-gonic/gin"
)

// TunnelController serves the Tunnels page: CRUD for persisted reverse tunnels,
// start/stop/enable, setup link + token issuance and setup-link import. The
// whole group is super-admin only.
type TunnelController struct {
	BaseController

	tunnelService service.TunnelService
}

// NewTunnelController creates the super-admin Tunnels API under /panel/api/tunnels.
func NewTunnelController(g *gin.RouterGroup) *TunnelController {
	a := &TunnelController{}
	a.initRouter(g)
	return a
}

func (a *TunnelController) initRouter(g *gin.RouterGroup) {
	g = g.Group("/tunnels")
	g.Use(requireSuperAdmin())

	g.GET("/list", a.list)
	g.GET("/get/:id", a.get)
	g.POST("/add", a.add)
	g.POST("/update/:id", a.update)
	g.POST("/del/:id", a.del)
	g.POST("/start/:id", a.start)
	g.POST("/stop/:id", a.stop)
	g.POST("/enable/:id", a.setEnabled)
	g.GET("/setup/:id", a.setup)
	g.POST("/parse-link", a.parseLink)
}

func (a *TunnelController) list(c *gin.Context) {
	list, err := a.tunnelService.ListTunnels()
	jsonObj(c, list, err)
}

func (a *TunnelController) get(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.tunnels.title"), err)
		return
	}
	v, err := a.tunnelService.GetTunnel(id)
	jsonObj(c, v, err)
}

func (a *TunnelController) add(c *gin.Context) {
	form := &service.TunnelInput{}
	if err := c.ShouldBind(form); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.tunnels.add"), err)
		return
	}
	view, err := a.tunnelService.AddTunnel(*form)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.tunnels.add"), err)
		return
	}
	jsonMsgObj(c, I18nWeb(c, "pages.tunnels.add"), view, nil)
}

func (a *TunnelController) update(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.tunnels.edit"), err)
		return
	}
	form := &service.TunnelInput{}
	if err := c.ShouldBind(form); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.tunnels.edit"), err)
		return
	}
	view, err := a.tunnelService.UpdateTunnel(id, *form)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.tunnels.edit"), err)
		return
	}
	jsonMsgObj(c, I18nWeb(c, "pages.tunnels.edit"), view, nil)
}

func (a *TunnelController) del(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.tunnels.del"), err)
		return
	}
	if err := a.tunnelService.DeleteTunnel(id); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.tunnels.del"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.tunnels.del"), nil)
}

func (a *TunnelController) start(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.tunnels.start"), err)
		return
	}
	if err := a.tunnelService.StartTunnel(id); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.tunnels.start"), err)
		return
	}
	view, _ := a.tunnelService.GetTunnel(id)
	jsonObj(c, view, nil)
}

func (a *TunnelController) stop(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.tunnels.stop"), err)
		return
	}
	if err := a.tunnelService.StopTunnel(id); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.tunnels.stop"), err)
		return
	}
	view, _ := a.tunnelService.GetTunnel(id)
	jsonObj(c, view, nil)
}

func (a *TunnelController) setEnabled(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.tunnels.title"), err)
		return
	}
	var form struct {
		Enabled bool `json:"enabled" form:"enabled"`
	}
	if err := c.ShouldBind(&form); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.tunnels.title"), err)
		return
	}
	if err := a.tunnelService.SetTunnelEnabled(id, form.Enabled); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.tunnels.title"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.tunnels.title"), nil)
}

// setup returns the token and importable setup link. The host hint is the
// request's host name so a server tunnel bound to a wildcard advertises the
// address the browser already reached the Iran panel on.
func (a *TunnelController) setup(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.tunnels.setupLink"), err)
		return
	}
	hint := c.Query("host")
	if hint == "" {
		hint = c.Request.Host
		if h, _, herr := net.SplitHostPort(hint); herr == nil {
			hint = h
		}
	}
	out, err := a.tunnelService.Setup(id, hint)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.tunnels.setupLink"), err)
		return
	}
	jsonObj(c, out, nil)
}

func (a *TunnelController) parseLink(c *gin.Context) {
	var form struct {
		Link string `json:"link" form:"link"`
	}
	if err := c.ShouldBind(&form); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.tunnels.importLink"), err)
		return
	}
	in, err := a.tunnelService.ParseSetupLink(form.Link)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.tunnels.importLink"), err)
		return
	}
	jsonObj(c, in, nil)
}

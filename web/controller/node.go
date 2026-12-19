package controller

import (
	"strconv"

	"github.com/mhsanaei/3x-ui/v2/web/service"

	"github.com/gin-gonic/gin"
)

// nodeSyncForm carries the inbound ids to push. Repeated `inboundIds` keys are
// how Qs's arrayFormat:'repeat' sends an array; blanks are dropped and an empty
// list means "all inbounds".
type nodeSyncForm struct {
	InboundIds []string `json:"inboundIds" form:"inboundIds"`
}

func (f *nodeSyncForm) ids() []int {
	out := make([]int, 0, len(f.InboundIds))
	for _, raw := range f.InboundIds {
		if raw == "" {
			continue
		}
		if id, err := strconv.Atoi(raw); err == nil && id > 0 {
			out = append(out, id)
		}
	}
	return out
}

// NodeController serves the Nodes page: node CRUD, the local node API key, and
// every remote operation (status, ping, speed test, restarts, inbound sync).
// The whole group is super-admin only.
type NodeController struct {
	BaseController

	nodeService service.NodeService
}

// NewNodeController creates the super-admin Nodes API under /panel/api/nodes.
func NewNodeController(g *gin.RouterGroup) *NodeController {
	a := &NodeController{}
	a.initRouter(g)
	return a
}

func (a *NodeController) initRouter(g *gin.RouterGroup) {
	g = g.Group("/nodes")
	g.Use(requireSuperAdmin())

	g.GET("/list", a.list)
	g.POST("/add", a.add)
	g.POST("/update/:id", a.update)
	g.POST("/del/:id", a.del)
	g.GET("/key", a.nodeKey)
	g.POST("/key/rotate", a.rotateNodeKey)

	g.POST("/test/:id", a.test)
	g.POST("/ping/:id", a.ping)
	g.POST("/speed/:id", a.speed)
	g.POST("/restart/xray/:id", a.restartXray)
	g.POST("/restart/panel/:id", a.restartPanel)

	g.GET("/inbounds/local", a.localInbounds)
	g.GET("/inbounds/:id", a.nodeInbounds)
	g.POST("/sync/push/:id", a.syncPush)
	g.POST("/sync/pull/:id", a.syncPull)
}

func (a *NodeController) list(c *gin.Context) {
	nodes, err := a.nodeService.ListNodes()
	jsonObj(c, nodes, err)
}

func (a *NodeController) add(c *gin.Context) {
	form := &service.NodeInput{}
	if err := c.ShouldBind(form); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.title"), err)
		return
	}
	view, err := a.nodeService.AddNode(*form)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.add"), err)
		return
	}
	jsonMsgObj(c, I18nWeb(c, "pages.nodes.add"), view, nil)
}

func (a *NodeController) update(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.edit"), err)
		return
	}
	form := &service.NodeInput{}
	if err := c.ShouldBind(form); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.edit"), err)
		return
	}
	view, err := a.nodeService.UpdateNode(id, *form)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.edit"), err)
		return
	}
	jsonMsgObj(c, I18nWeb(c, "pages.nodes.edit"), view, nil)
}

func (a *NodeController) del(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.del"), err)
		return
	}
	if err := a.nodeService.DeleteNode(id); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.del"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.nodes.del"), nil)
}

func (a *NodeController) nodeKey(c *gin.Context) {
	key, err := a.nodeService.LocalAPIKey()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.nodeKey"), err)
		return
	}
	jsonObj(c, gin.H{"key": key}, nil)
}

func (a *NodeController) rotateNodeKey(c *gin.Context) {
	key, err := a.nodeService.RegenerateLocalAPIKey()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.rotateKey"), err)
		return
	}
	jsonMsgObj(c, I18nWeb(c, "pages.nodes.rotateKey"), gin.H{"key": key}, nil)
}

func (a *NodeController) test(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.test"), err)
		return
	}
	st, err := a.nodeService.TestNode(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.test"), err)
		return
	}
	jsonObj(c, st, nil)
}

func (a *NodeController) ping(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.ping"), err)
		return
	}
	count, _ := strconv.Atoi(c.DefaultQuery("count", "8"))
	res, err := a.nodeService.PingNode(id, count)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.ping"), err)
		return
	}
	jsonObj(c, res, nil)
}

func (a *NodeController) speed(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.speed"), err)
		return
	}
	sizeBytes, err := service.ParseSpeedSize(c.DefaultQuery("size", ""))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.speed"), err)
		return
	}
	res, err := a.nodeService.SpeedTestNode(id, sizeBytes)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.speed"), err)
		return
	}
	jsonObj(c, res, nil)
}

func (a *NodeController) restartXray(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.restartXray"), err)
		return
	}
	if err := a.nodeService.RestartNodeXray(id); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.restartXray"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.nodes.restartXray"), nil)
}

func (a *NodeController) restartPanel(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.restartPanel"), err)
		return
	}
	if err := a.nodeService.RestartNodePanel(id); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.restartPanel"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.nodes.restartPanel"), nil)
}

func (a *NodeController) localInbounds(c *gin.Context) {
	var inboundService service.InboundService
	list, err := inboundService.GetAllInbounds()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.sync"), err)
		return
	}
	type brief struct {
		Id       int    `json:"id"`
		Remark   string `json:"remark"`
		Protocol string `json:"protocol"`
		Port     int    `json:"port"`
		Tag      string `json:"tag"`
	}
	out := make([]brief, 0, len(list))
	for _, ib := range list {
		if ib == nil {
			continue
		}
		out = append(out, brief{Id: ib.Id, Remark: ib.Remark, Protocol: string(ib.Protocol), Port: ib.Port, Tag: ib.Tag})
	}
	jsonObj(c, out, nil)
}

func (a *NodeController) nodeInbounds(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.sync"), err)
		return
	}
	items, err := a.nodeService.NodeInbounds(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.sync"), err)
		return
	}
	type brief struct {
		Id       int    `json:"id"`
		Remark   string `json:"remark"`
		Protocol string `json:"protocol"`
		Port     int    `json:"port"`
		Tag      string `json:"tag"`
	}
	out := make([]brief, 0, len(items))
	for _, ib := range items {
		out = append(out, brief{Id: ib.Id, Remark: ib.Remark, Protocol: string(ib.Protocol), Port: ib.Port, Tag: ib.Tag})
	}
	jsonObj(c, out, nil)
}

func (a *NodeController) syncPush(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.sync"), err)
		return
	}
	form := &nodeSyncForm{}
	if err := c.ShouldBind(form); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.sync"), err)
		return
	}
	res, err := a.nodeService.PushInbounds(id, form.ids())
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.sync"), err)
		return
	}
	jsonMsgObj(c, I18nWeb(c, "pages.nodes.syncDone"), res, nil)
}

func (a *NodeController) syncPull(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.sync"), err)
		return
	}
	res, err := a.nodeService.PullInbounds(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.sync"), err)
		return
	}
	jsonMsgObj(c, I18nWeb(c, "pages.nodes.syncDone"), res, nil)
}

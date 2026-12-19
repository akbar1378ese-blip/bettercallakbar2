package controller

import (
	"net/http"
	"strings"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/mhsanaei/3x-ui/v2/web/session"

	"github.com/gin-gonic/gin"
)

// apiTokenService verifies bearer tokens on /panel/api. Stateless.
var apiTokenService service.ApiTokenService

// APIController handles the main API routes for the vpn-ui panel, including inbounds and server management.
type APIController struct {
	BaseController
	inboundController *InboundController
	serverController  *ServerController
	nodeController    *NodeController
	tunnelController  *TunnelController
	Tgbot             service.Tgbot
}

// NewAPIController creates a new APIController instance and initializes its routes.
func NewAPIController(g *gin.RouterGroup, customGeo *service.CustomGeoService) *APIController {
	a := &APIController{}
	a.initRouter(g, customGeo)
	return a
}

// checkAPIAuth accepts either a browser cookie session or an API token in
// `Authorization: Bearer <token>`, and otherwise returns 404 for unauthenticated
// API requests to hide the existence of API endpoints from unauthorized users.
//
// A bearer request that is presented but invalid answers 401 JSON rather than
// 404: a scripted client (MirzaBot) needs to tell "your token is wrong" apart
// from "this endpoint does not exist", and no cookie session is touched.
func (a *APIController) checkAPIAuth(c *gin.Context) {
	if header := strings.TrimSpace(c.GetHeader("Authorization")); header != "" {
		parts := strings.SplitN(header, " ", 2)
		if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			user, err := apiTokenService.Authenticate(parts[1])
			if err != nil {
				pureJsonMsg(c, http.StatusUnauthorized, false, err.Error())
				c.Abort()
				return
			}
			session.SetRequestUser(c, user)
			c.Next()
			return
		}
	}
	if !session.IsLogin(c) {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	c.Next()
}

// initRouter sets up the API routes for inbounds, server, and other endpoints.
func (a *APIController) initRouter(g *gin.RouterGroup, customGeo *service.CustomGeoService) {
	// Main API group
	api := g.Group("/panel/api")
	api.Use(a.checkAPIAuth)

	// Inbounds API
	inbounds := api.Group("/inbounds")
	a.inboundController = NewInboundController(inbounds)

	// Clients API: the account-centric read model behind the Clients page. Same
	// claim as the inbounds group because it shows the same accounts from the other
	// side; the rows are narrowed per caller inside the service.
	clients := api.Group("/clients")
	clients.Use(requirePerm(model.PermAccessInbounds))
	NewClientsController(clients)
	// The 3x-ui v3 / MirzaBot-compatible client API on the same group. Its
	// static /list and /assignable routes belong to the Clients page above; the
	// rest are registered by NewAPIClientsController.
	NewAPIClientsController(clients)

	// Server API
	server := api.Group("/server")
	a.serverController = NewServerController(server)

	// Custom geo sources feed Xray routing, so they follow the Xray permission. They
	// are ALSO read by the overview's geofiles dialog, which is why the group takes
	// either claim: the Xray bit alone left the dialog unreachable for anyone whose
	// only claim on it is the overview, which is every reseller. The writes inside
	// still ask for the overview bit specifically.
	customGeoGroup := api.Group("/custom-geo")
	customGeoGroup.Use(requireXrayOrOverviewManage())
	NewCustomGeoController(customGeoGroup, customGeo)

	// Extra routes
	// Mails the entire SQLite DB (every admin's inbounds, client credentials, and
	// the users table with its bcrypt hashes) to a Telegram chat: escalation-class.
	// Nodes and Tunnels APIs: super-admin only, gated inside each controller.
	a.nodeController = NewNodeController(api)
	a.tunnelController = NewTunnelController(api)

	// Panel-to-panel node API: sibling of /panel/api at the base path, key auth.
	NewNodeAPIController(g)

	api.GET("/backuptotgbot", requireOverviewManage(), a.BackuptoTgbot)
}

// BackuptoTgbot sends a backup of the panel data to Telegram bot admins.
func (a *APIController) BackuptoTgbot(c *gin.Context) {
	a.Tgbot.SendBackupToAdmins()
}

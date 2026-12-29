package server

import "github.com/go-chi/chi/v5"

func (s *Server) mountStockLink(r chi.Router) {
	r.Get("/link", linkRead(s.apiSvc.LinkStatus))
	r.Get("/link/inventory", linkRead(s.apiSvc.LinkInventory))
	r.Get("/link/ingress", linkRead(s.apiSvc.LinkIngressStatus))
	s.mountIngressCommands(r, "reserve", "release", "prepare", "start", "confirm", "return")
	r.Get("/link/traffic", s.apiLinkTraffic)
	r.Put("/link/role", linkMutation(s.apiSvc.SetLinkRole))
	r.Post("/link/pairing-codes", linkWrite(s.apiSvc.IssueLinkPairingCode))
	r.Post("/link/pair", linkMutation(s.apiSvc.PairLink))
	r.Put("/link/destinations", linkMutation(s.apiSvc.SetLinkDestinations))
	r.Put("/link/org-grants", linkMutation(s.apiSvc.SetLinkOrgGrants))
	r.Post("/link/peers/{name}/remove", s.apiRemoveLinkPeer)
	r.Post("/link/unpair", s.apiUnpairLink)
}

package mcpsrv

func linkTools() []toolRegistration {
	return []toolRegistration{
		{"krill_link_status", registerLinkStatus},
		{toolLinkInventory, registerLinkInventory},
		{toolLinkIngressStatus, registerLinkIngressStatus},
		ingressTool("reserve", "Reserve one relay hostname for the named peer and its exact ID from ingress status."),
		ingressTool("release", "Remove one relay reservation only for its expected peer ID; does not change DNS."),
		ingressTool("operation", "Read an ingress operation by ID or current for the head. Does not prove live admission."),
		ingressTool("prepare", "Check the configured prepared app without deploying. Use a new 32-character lowercase hex request_id and expected_head from operation current."),
		ingressTool("start", "Start a timed gateway trial for the prepared operation. Can disconnect the API. Reconnect and read operation before confirming."),
		ingressTool("confirm", "Confirm only the witnessed pending operation before its deadline. Requires explicit approval."),
		ingressTool("return", "Close admission and restore the stock gateway. Start with attempt 1; never advance it automatically. May disconnect the API."),
		{"krill_link_traffic", registerLinkTraffic},
		{"krill_link_set_role", registerLinkSetRole},
		{"krill_link_pairing_code", registerLinkPairingCode},
		{"krill_link_pair", registerLinkPair},
		{"krill_link_set_destinations", registerLinkSetDestinations},
		{"krill_link_set_org_grants", registerLinkSetOrgGrants},
		{"krill_link_remove_peer", registerLinkRemovePeer},
		{"krill_link_unpair", registerLinkUnpair},
		{"krill_app_link", registerAppLink},
		{"krill_app_set_egress", registerAppSetEgress},
	}
}

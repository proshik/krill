package client

import "context"

func (c *Client) SaveResources(ctx context.Context, ref string, raw []byte) (RuntimeSaved, error) {
	return c.saveSettings(ctx, ref, "resources", raw)
}

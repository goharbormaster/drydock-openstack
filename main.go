package main

import (
	"log/slog"
	"os"
	"strings"

	model "github.com/goharbormaster/harbormaster/pkg/plugins"
	"github.com/hashicorp/go-plugin"
)

// pluginLoggerHandler renders JSON log lines in the hclog shape the
// go-plugin host expects (@message/@level keys, lowercase level).
func pluginLoggerHandler() slog.Handler {
	return slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelDebug,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			switch a.Key {
			case slog.MessageKey:
				a.Key = "@message"
			case slog.LevelKey:
				a.Key = "@level"
				a.Value = slog.StringValue(strings.ToLower(a.Value.String()))
			}
			return a
		},
	})
}

func main() {
	slog.SetDefault(slog.New(pluginLoggerHandler()))
	plugin.Serve(&plugin.ServeConfig{
		HandshakeConfig: model.Handshake,
		Plugins: map[string]plugin.Plugin{
			model.DrydockPluginName: &model.DrydockPlugin{Impl: &OpenStackClient{}},
		},
	})
}

func (c *OpenStackClient) GetConnectionSchema() ([]model.ConnFieldSchema, error) {
	return ConnectionSchema, nil
}

func (c *OpenStackClient) GetAdditionalSchema() ([]model.AdditionalFieldSchema, error) {
	return AdditionalSchema, nil
}

func (c *OpenStackClient) GetSettingsSchema() ([]model.SettingsFieldSchema, error) {
	return SettingsSchema, nil
}

func (c *OpenStackClient) GetPerNodeSchema() ([]model.PerNodeFieldSchema, error) {
	return PerNodeSchema, nil
}

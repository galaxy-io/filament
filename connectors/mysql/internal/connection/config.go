package connection

import (
	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/internal/dbconfig"
)

const defaultPort = 3306

// Fields returns the connection-scoped configuration shared by the source and
// sink. product names the server in the help text.
func Fields(product, reverseTunnelHost string) []filament.ConfigField {
	fields := dbconfig.VisibleWhen(dbconfig.MethodFields)
	return append([]filament.ConfigField{
		dbconfig.MethodConfigField(),
		dbconfig.DSNConfigField(product + " URL or driver DSN"),
		{Name: "host", Type: filament.FieldString, Required: true, Scope: filament.ScopeConnection, VisibleWhen: fields, Help: product + " server hostname"},
		{Name: "port", Type: filament.FieldInt, Default: defaultPort, Scope: filament.ScopeConnection, VisibleWhen: fields, Help: product + " server port"},
		{Name: "username", Type: filament.FieldString, Required: true, Scope: filament.ScopeConnection, VisibleWhen: fields, Help: product + " username"},
		{Name: "password", PreservesContinuity: true, Type: filament.FieldSecret, Required: true, Scope: filament.ScopeConnection, VisibleWhen: fields, Help: product + " password"},
		{Name: "database_name", Type: filament.FieldString, Required: true, Scope: filament.ScopeConnection, VisibleWhen: fields, Help: "Database to connect to"},
		{Name: "tls_mode", Type: filament.FieldEnum, Default: "preferred", Enum: []filament.EnumOption{
			{Value: "false", Label: "Disable"},
			{Value: "preferred", Label: "Prefer"},
			{Value: "true", Label: "Require"},
			{Value: "skip-verify", Label: "Require, skip verification"},
		}, Scope: filament.ScopeConnection, VisibleWhen: fields, Help: product + " TLS mode"},
	}, dbconfig.TunnelConfigField(reverseTunnelHost))
}

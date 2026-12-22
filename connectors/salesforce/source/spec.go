package salesforce

import "github.com/galaxy-io/filament"

// Spec describes the source's configuration.
func (s *Source) Spec() filament.ConnectorSpec {
	usesClientCredentials := &filament.FieldCondition{Field: "auth_method", Values: []string{authClientCredentials}}
	return filament.ConnectorSpec{
		Name: "salesforce", DisplayName: "Salesforce", Version: "1",
		APIVersion:   defaultAPIVersion,
		Description:  "Customer relationship management platform connecting customers, employees, and operations",
		DarkLogoURL:  "<TODO>",
		LightLogoURL: "<TODO>",
		Modes:        []filament.ReadMode{filament.ModeFull, filament.ModeIncremental},
		SourcePolicies: filament.SourcePolicies(
			filament.IngestionFullReplace, filament.IngestionFullUpsert, filament.IngestionFullAppend,
			filament.IngestionIncrementalUpsert, filament.IngestionIncrementalAppend,
		),
		Config: filament.ConfigSchema{Fields: []filament.ConfigField{
			{
				Name: "domain_name", Type: filament.FieldString, Required: true, Scope: filament.ScopeConnection,
				Help: "Full domain name (i.e. myDomainName.my.salesforce.com)",
			},
			{
				Name: "api_version", Type: filament.FieldString, Default: defaultAPIVersion, Scope: filament.ScopeConnection,
				Help: "Salesforce API version, such as " + defaultAPIVersion,
			},
			{
				Name: "auth_method", Type: filament.FieldEnum, Required: true, Default: authClientCredentials, Scope: filament.ScopeConnection,
				Help: "How Filament authenticates to Salesforce",
				Enum: []filament.EnumOption{
					{Value: authClientCredentials, Label: "Client Credentials"},
					{Value: authJWTBearer, Label: "JWT Bearer"},
				},
			},
			{
				Name: "client_id", Type: filament.FieldSecret, Required: true, Scope: filament.ScopeConnection,
				VisibleWhen: usesClientCredentials,
				Help:        "The consumer key of the external client app",
			},
			{
				Name: "client_secret", Type: filament.FieldSecret, Required: true, Scope: filament.ScopeConnection,
				VisibleWhen: usesClientCredentials,
				Help:        "The consumer secret of the external client app",
			},
		}},
		Resources: filament.ResourceCapabilities{Discoverable: true, PerResourceCursor: true},
	}
}

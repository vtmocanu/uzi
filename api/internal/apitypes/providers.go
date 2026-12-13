package apitypes

import "time"

// ModelEntryDTO is one mapped gateway model of a provider (PRD #4320). Effort is optional (issue #5115):
// absent means the run's own effort applies; otherwise one of low, medium, high, xhigh, max or off (off
// sends no reasoning effort for that model).
type ModelEntryDTO struct {
	Model         string `json:"model"`
	ContextWindow *int   `json:"context_window,omitempty"`
	Effort        string `json:"effort,omitempty"`
}

// ModelMapDTO carries the engine-specific model map. Claude requires haiku; Codex requires
// default. Optional entries retain their exact uzi-visible model IDs.
type ModelMapDTO struct {
	Default    *ModelEntryDTO `json:"default,omitempty"`
	GPT6Astra  *ModelEntryDTO `json:"gpt-6-astra,omitempty"`
	GPT56Sol   *ModelEntryDTO `json:"gpt-5.6-sol,omitempty"`
	GPT6Sol    *ModelEntryDTO `json:"gpt-6-sol,omitempty"`
	GPT61Sol   *ModelEntryDTO `json:"gpt-6.1-sol,omitempty"`
	GPT62Sol   *ModelEntryDTO `json:"gpt-6.2-sol,omitempty"`
	GPT62Astra *ModelEntryDTO `json:"gpt-6.2-astra,omitempty"`
	GPT63Astra *ModelEntryDTO `json:"gpt-6.3-astra,omitempty"`
	GPT6Luna   *ModelEntryDTO `json:"gpt-6-luna,omitempty"`
	Opus       *ModelEntryDTO `json:"opus,omitempty"`
	Sonnet     *ModelEntryDTO `json:"sonnet,omitempty"`
	Haiku      ModelEntryDTO  `json:"haiku,omitzero"`
	Fable      *ModelEntryDTO `json:"fable,omitempty"`
}

// ProviderProbeDTO is the latest stored probe result of a provider's current revision. The two
// results are separate vocabulary strings; neither certifies full compatibility.
type ProviderProbeDTO struct {
	AuthResult string    `json:"auth_result"`
	ToolResult string    `json:"tool_result,omitempty"`
	ProbedAt   time.Time `json:"probed_at"`
}

// ProviderTestResultDTO is the 200 body of a provider Test (POST /api/me/providers/{id}/test and
// POST /api/admin/providers/{id}/test): this invocation's probe result (on the user route it can
// differ from the stored row if two Tests of the same key overlap) plus KeyShapeWarning, set only when
// up-to-date workers refuse cross-checks with the tested key (issue #4948, PRD #4322 D38):
// "structural_character" or "number_only". It never carries the key or any part or preview of it
// (prefix, suffix, length, hash); KeyShapeWarning, one of two fixed words, is the only value
// computed from the key's characters.
//
// EffortCheck is the third, separate check of a Test (issue #5112): whether the gateway accepted a
// request carrying the effort fields a real run sends. It is present in every Test response
// (an older server omits the key rather than sending null), and it is returned only: never stored
// and never written to the admin audit line.
type ProviderTestResultDTO struct {
	Probe           *ProviderProbeDTO       `json:"probe"`
	KeyShapeWarning string                  `json:"key_shape_warning,omitempty"`
	EffortCheck     *ProviderEffortCheckDTO `json:"effort_check"`
}

// ProviderEffortCheckDTO is the outcome of the effort step of a provider Test (issue #5112). Every
// string is a closed vocabulary or a value the caller or the provider definition already holds; none
// comes from the gateway's reply.
//
//   - Outcome: "accepted", "rejected", "inconclusive" or "not_run". A pass means only that the gateway
//     accepted this one request; it may ignore effort.
//   - Level: the effort level the request carried (low, medium, high, xhigh or max); empty when no
//     request was made because no level applied.
//   - Model: the provider's mapped probe model the request named, from the provider's own model map.
//   - Source: where Level came from: "requested" (the caller named it), "user_default" (the caller's
//     saved preference), "provider_model" (the level the provider's probe model entry pins, used when
//     the caller named none and has no saved level) or "builtin" (the product default); empty when no
//     level was resolved. A
//     runtime_default not_run carries source "user_default" with no level; on the admin route
//     no level means no source.
//   - Reason: set only with Outcome "not_run": "auth_not_ok", "runtime_default" (the caller's
//     preference is to leave effort to the runtime, so none is sent), "level_required" (an
//     organization key is tested only with an explicit level), "model_effort_off" (the provider's probe
//     model entry sets effort off, so none is sent even when a level was picked) or "no_wire_value".
type ProviderEffortCheckDTO struct {
	Outcome string `json:"outcome"`
	Level   string `json:"level,omitempty"`
	Model   string `json:"model,omitempty"`
	Source  string `json:"source,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// ProviderDTO is one user-defined model provider with its current revision. It never carries the
// key: HasKey and KeyEnabled are the only key state a client sees.
type ProviderDTO struct {
	ID              string      `json:"id"`
	Name            string      `json:"name"`
	Engine          string      `json:"engine"`
	Retired         bool        `json:"retired"`
	CurrentRevision int         `json:"current_revision"`
	Protocol        string      `json:"protocol"`
	BaseURL         string      `json:"base_url"`
	AuthStyle       string      `json:"auth_style"`
	ModelMap        ModelMapDTO `json:"model_map"`
	// CredentialMode is null for a personal provider, "per_user_key" for an admin-shared definition
	// (PRD #4324): HasKey, KeyEnabled and Probe then describe the CALLER's own key only; and
	// "operator_key" for an organization-funded definition (PRD #4540): HasKey and KeyEnabled then
	// describe the organization key's presence and enablement, and Probe is null.
	CredentialMode *string           `json:"credential_mode"`
	HasKey         bool              `json:"has_key"`
	KeyEnabled     bool              `json:"key_enabled"`
	Probe          *ProviderProbeDTO `json:"probe"`
}

// AdminSharedProviderDTO is an admin-shared provider definition as an admin reads it (PRD #4324):
// the definition fields plus two counts. It carries no key and no per-user Test evidence.
type AdminSharedProviderDTO struct {
	ID                string      `json:"id"`
	Name              string      `json:"name"`
	Engine            string      `json:"engine"`
	Retired           bool        `json:"retired"`
	CurrentRevision   int         `json:"current_revision"`
	Protocol          string      `json:"protocol"`
	BaseURL           string      `json:"base_url"`
	AuthStyle         string      `json:"auth_style"`
	ModelMap          ModelMapDTO `json:"model_map"`
	CredentialMode    string      `json:"credential_mode"`
	SelectedUserCount int64       `json:"selected_user_count"`
	AttachedKeyCount  int64       `json:"attached_key_count"`
	// OperatorAllUsers and NamedGrantCount are the recipients of an organization-funded definition
	// (PRD #4540 M2): every user when the switch is on, plus the number of individually named grants.
	// Always present (false and 0 for a per-user-key definition). Never a user id: the grant reader
	// (GET /api/admin/providers/{id}/grants) pages those.
	OperatorAllUsers bool  `json:"operator_all_users"`
	NamedGrantCount  int64 `json:"named_grant_count"`
	// OperatorKey is present only for an organization-funded definition (credential_mode
	// "operator_key", PRD #4540): the state of its one organization key. Never the key, its
	// ciphertext or its revision counter.
	OperatorKey *AdminOperatorKeyDTO `json:"operator_key,omitempty"`
}

// AdminProviderGrantsDTO is one page of GET /api/admin/providers/{id}/grants (PRD #4540 M2). Grant
// items carry only the user id; the admin UI joins them to the admin user list. NextCursor is null on the
// last page.
type AdminProviderGrantsDTO struct {
	OperatorAllUsers bool                    `json:"operator_all_users"`
	NamedGrantCount  int64                   `json:"named_grant_count"`
	Grants           []AdminProviderGrantDTO `json:"grants"`
	NextCursor       *string                 `json:"next_cursor"`
}

// AdminProviderGrantDTO is one named recipient of an organization-funded definition.
type AdminProviderGrantDTO struct {
	UserID string `json:"user_id"`
}

// AdminRevokeRecipientsDTO is the POST /api/admin/providers/{id}/revoke-recipients response: how many
// named grants the revoke removed (the all-users switch is turned off as well).
type AdminRevokeRecipientsDTO struct {
	NamedGrantsRemoved int64 `json:"named_grants_removed"`
}

// AdminOperatorKeyDTO is the state of an organization key as an admin reads it: whether one is set,
// whether it is enabled, when it was set, and the latest Test evidence for that exact key (nil
// until a probe ran against the current key and revision).
type AdminOperatorKeyDTO struct {
	Present bool              `json:"present"`
	Enabled bool              `json:"enabled"`
	SetAt   *time.Time        `json:"set_at,omitempty"`
	Probe   *ProviderProbeDTO `json:"probe,omitempty"`
}

// AdminSharedProviderListDTO is the GET /api/admin/providers response.
type AdminSharedProviderListDTO struct {
	Providers []AdminSharedProviderDTO `json:"providers"`
}

// ProviderCreateRequest is the POST /api/me/providers body. It never carries a key: the key is
// added from the web Settings only.
type ProviderCreateRequest struct {
	Name      string      `json:"name"`
	Engine    string      `json:"engine"`
	Protocol  string      `json:"protocol"`
	BaseURL   string      `json:"base_url"`
	AuthStyle string      `json:"auth_style"`
	ModelMap  ModelMapDTO `json:"model_map"`
}

// ProviderPatchRequest is the PATCH /api/me/providers/{id} body: a rename and/or a wholesale
// model-map replacement. Nil fields are left alone.
type ProviderPatchRequest struct {
	Name     *string      `json:"name,omitempty"`
	ModelMap *ModelMapDTO `json:"model_map,omitempty"`
}

// ProviderListDTO is the GET /api/me/providers response. Enabled is false when the operator has
// not configured UZI_PROVIDER_ALLOWED_BASE_URLS: the feature is off and the list is empty.
// AllowedBaseURLs echoes the operator's exact allowlist entries so a user can pick one; it is
// an empty array when the feature is off.
type ProviderListDTO struct {
	Enabled         bool          `json:"enabled"`
	Providers       []ProviderDTO `json:"providers"`
	AllowedBaseURLs []string      `json:"allowed_base_urls"`
}

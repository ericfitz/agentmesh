package access

// requirement is what an access table row asks of the caller after the
// scope gate and visibility steps (the contract's access table).
type requirement uint8

// The requirements of the slice's rows. The zero value is no requirement
// and is never a row.
const (
	reqOpen                 requirement = iota + 1 // open: no server token needed; Allowed here is not authorization
	reqAuthenticated                               // any authenticated caller
	reqAdministrator                               // access-42
	reqRegistrationToken                           // update_client: RFC 7592 registration access token
	reqTokenHolder                                 // revoke_token: possession of the server token (identity-26)
	reqSee                                         // access-13
	reqRead                                        // read on the channel
	reqWrite                                       // write on the channel
	reqAdmin                                       // admin on the channel; a server administrator holds it (access-11)
	reqReadOrAdministrator                         // read on the channel, or a server administrator (access-21)
	reqChannelAdministrator                        // a server administrator, on a channel that exists
	reqOwnSession                                  // access-40
	reqUnsubscribe                                 // access-15
	reqCreation                                    // access-16
	reqHumanWrite                                  // a human with write on the channel (memory-42)
)

// table has one row per operation of the slice, keyed by snake_case name.
// An operation with no row is ErrNoRow.
var table = map[string]requirement{
	// Open rows: no server token is required. Allowed here means only that
	// no server token is needed and is not authorization; the OAuth
	// endpoints enforce registration mode (identity-11) or the grant's own
	// authentication themselves.
	"get_authorization_server_metadata": reqOpen, // Allowed is not authorization
	"register_client":                   reqOpen, // by registration mode (identity-11); Allowed is not authorization
	"issue_token":                       reqOpen, // the grant's own authentication; Allowed is not authorization
	"get_info":                          reqOpen, // api-71; Allowed is not authorization
	"get_liveness":                      reqOpen, // Allowed is not authorization

	// OAuth credential-authorized rows: no server token; the handler passes
	// the looked-up credential view through ClientUpdateFacts or RevocationFacts.
	"update_client": reqRegistrationToken, // RFC 7592 registration access token
	"revoke_token":  reqTokenHolder,       // possession of the server token (identity-26)

	"whoami":          reqAuthenticated,
	"list_identities": reqAuthenticated, // filtered by access-30
	"list_channels":   reqAuthenticated, // filtered by access-13
	"search":          reqAuthenticated, // filtered by search-20
	"memory_feedback": reqAuthenticated, // filtered by memory-31
	"open_session":    reqAuthenticated,

	"create_enrollment_token": reqAdministrator,
	"list_enrollment_tokens":  reqAdministrator,
	"revoke_enrollment_token": reqAdministrator,
	"create_identity":         reqAdministrator,
	"reset_credential":        reqAdministrator,
	"retire_identity":         reqAdministrator,
	"create_scope":            reqAdministrator,
	"list_scopes":             reqAdministrator,
	"mark_scope_done":         reqAdministrator,
	"retire_scope":            reqAdministrator,

	"create_channel": reqCreation,
	"get_channel":    reqSee,
	"get_history":    reqRead,
	"subscribe":      reqRead,
	"send_message":   reqWrite,
	"unsubscribe":    reqUnsubscribe,

	"get_acl":                   reqReadOrAdministrator,
	"change_acl":                reqAdmin,
	"rename_channel":            reqAdmin,
	"delete_channel":            reqAdmin,
	"set_channel_catchup_bound": reqAdmin,
	"redact_message":            reqAdmin,
	"set_channel_retention":     reqChannelAdministrator,

	"create_task":        reqWrite,
	"update_task":        reqWrite,
	"claim_task":         reqWrite,
	"release_task":       reqWrite,
	"defer_task":         reqWrite,
	"undefer_task":       reqWrite,
	"delete_task":        reqWrite,
	"create_memory":      reqWrite,
	"edit_memory":        reqWrite,
	"delete_memory":      reqWrite,
	"get_memory":         reqRead,
	"get_memory_history": reqRead,
	"restore_memory":     reqHumanWrite,
	"clear_memory_flag":  reqHumanWrite,
	"get_task":           reqRead,
	"list_tasks":         reqRead,
	"list_task_comments": reqRead,
	"get_task_history":   reqRead,

	"receive":       reqOwnSession,
	"watch":         reqOwnSession,
	"touch_session": reqOwnSession,
	"close_session": reqOwnSession,
}

package access

// requirement is what an access table row asks of the caller after the
// scope gate and visibility steps (the contract's access table).
type requirement uint8

// The requirements of the slice's rows. The zero value is no requirement
// and is never a row.
const (
	reqOpen          requirement = iota + 1 // open: no server token needed
	reqAuthenticated                        // any authenticated caller
	reqAdministrator                        // access-42
	reqSee                                  // access-13
	reqRead                                 // read on the channel
	reqWrite                                // write on the channel
	reqOwnSession                           // access-40
	reqUnsubscribe                          // access-15
	reqCreation                             // access-16
)

// table has one row per operation of the slice, keyed by snake_case name.
// An operation with no row is ErrNoRow.
var table = map[string]requirement{
	// Open rows: no server token; OAuth endpoints authenticate the grant,
	// client or registration access token themselves.
	"get_authorization_server_metadata": reqOpen,
	"register_client":                   reqOpen, // by registration mode (identity-11)
	"update_client":                     reqOpen, // the registration access token
	"issue_token":                       reqOpen, // the grant's own authentication
	"revoke_token":                      reqOpen, // the token's holder (identity-26)
	"get_info":                          reqOpen, // api-71
	"get_liveness":                      reqOpen,

	"whoami":          reqAuthenticated,
	"list_identities": reqAuthenticated, // filtered by access-30
	"list_channels":   reqAuthenticated, // filtered by access-13
	"open_session":    reqAuthenticated,

	"create_enrollment_token": reqAdministrator,
	"list_enrollment_tokens":  reqAdministrator,
	"revoke_enrollment_token": reqAdministrator,
	"create_identity":         reqAdministrator,
	"reset_credential":        reqAdministrator,
	"retire_identity":         reqAdministrator,

	"create_channel": reqCreation,
	"get_channel":    reqSee,
	"get_history":    reqRead,
	"subscribe":      reqRead,
	"send_message":   reqWrite,
	"unsubscribe":    reqUnsubscribe,

	"receive":       reqOwnSession,
	"watch":         reqOwnSession,
	"touch_session": reqOwnSession,
	"close_session": reqOwnSession,
}

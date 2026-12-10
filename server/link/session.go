package link

// FeatureSession is the frame set for interactive sessions: programs that
// run on the sensor on a terminal, outlive the hub connection, and are
// attached to and detached from by the hub.
const FeatureSession = "session/1"

// Session frame types. Every body names its session by SID, which the hub
// chose when it opened it.
const (
	TypeOpen     = "open"     // hub: start a program in a new session, attached
	TypeAttach   = "attach"   // hub: attach to a running session
	TypeDetach   = "detach"   // hub: stop sending its output
	TypeInput    = "input"    // hub: bytes for the program's terminal
	TypeResize   = "resize"   // hub: the attached terminal's size
	TypeKill     = "kill"     // hub: end the session
	TypeOutput   = "output"   // sensor: bytes from the program's terminal
	TypeState    = "state"    // sensor: an attach, a refusal, or an end
	TypeSessions = "sessions" // sensor: its sessions, after ready
)

// MaxTermSize bounds a session terminal's columns and rows.
const MaxTermSize = 1000

// ValidSize says whether cols by rows is a size a session terminal may have.
func ValidSize(cols, rows int) bool {
	return cols > 0 && rows > 0 && cols <= MaxTermSize && rows <= MaxTermSize
}

// Open starts Program in session SID, attached as Att.
type Open struct {
	SID     string `json:"sid"`
	Att     uint64 `json:"att"`
	Program string `json:"program"`
	Input   []byte `json:"input,omitempty"` // JSON
	Owner   string `json:"owner"`
	Tenant  string `json:"tenant"` // the owner's
	Cols    int    `json:"cols"`
	Rows    int    `json:"rows"`
	Expires int64  `json:"exp"` // unix seconds: not started after this
}

// Attach attaches session SID as Att, for Owner of Tenant, at this size.
// The sensor answers with a redraw of the screen, then the program's output.
type Attach struct {
	SID    string `json:"sid"`
	Att    uint64 `json:"att"`
	Owner  string `json:"owner"`
	Tenant string `json:"tenant"`
	Cols   int    `json:"cols"`
	Rows   int    `json:"rows"`
}

// Detach detaches attachment Att of session SID. The program runs on.
type Detach struct {
	SID string `json:"sid"`
	Att uint64 `json:"att"`
}

// Input is bytes typed into attachment Att of session SID.
type Input struct {
	SID  string `json:"sid"`
	Att  uint64 `json:"att"`
	Data []byte `json:"d"`
}

// Resize is attachment Att's new terminal size.
type Resize struct {
	SID  string `json:"sid"`
	Att  uint64 `json:"att"`
	Cols int    `json:"cols"`
	Rows int    `json:"rows"`
}

// Kill ends session SID.
type Kill struct {
	SID string `json:"sid"`
}

// Output is bytes from session SID's terminal, for attachment Att.
type Output struct {
	SID  string `json:"sid"`
	Att  uint64 `json:"att"`
	Data []byte `json:"d"`
}

// Session states.
const (
	StateAttached = "attached" // Att is attached; output follows
	StateRefused  = "refused"  // Att was not attached: Message says why
	StateDetached = "detached" // Att was detached by the sensor: Message says why
	StateEnded    = "ended"    // the program ended with Exit
)

// State reports a change in session SID.
type State struct {
	SID     string `json:"sid"`
	Att     uint64 `json:"att,omitempty"`
	State   string `json:"state"`
	Exit    int    `json:"exit,omitempty"`
	Message string `json:"message,omitempty"`
}

// SessionInfo describes one running session.
type SessionInfo struct {
	SID     string `json:"sid"`
	Program string `json:"program"`
	Owner   string `json:"owner"`
	Tenant  string `json:"tenant"`
	Started int64  `json:"started"` // unix seconds
	Cols    int    `json:"cols"`
	Rows    int    `json:"rows"`
	// Detached is when it was last detached, unix seconds; zero while it
	// has never been attached since the sensor started.
	Detached int64 `json:"detached,omitempty"`
}

// Sessions lists the sensor's running sessions, sent after each ready that
// lists FeatureSession, so a hub that restarted knows them again.
type Sessions struct {
	Sessions []SessionInfo `json:"sessions"`
}

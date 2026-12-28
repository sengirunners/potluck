package admitd

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sengirunners/potluck/kit/atomicfile"
	"github.com/sengirunners/potluck/kit/config"
)

// State is everything a controller remembers, all of it in the lease file:
// a controller started again from it refuses whatever the old one would.
type State struct {
	Leases map[string]Lease // by id
	Marks
}

// Marks is what is remembered besides the leases.
type Marks struct {
	// Past is hostguard.Guards.Past after the last look.
	Past []string `json:"guards_past,omitempty"`
	// LastReclaim is when a guard last took a lease back.
	LastReclaim Stamp `json:"last_reclaim"`
	// OthersOpen is since when every guard but net has been open; zero while
	// one is not.
	OthersOpen Stamp     `json:"others_open_since"`
	Cooldown   *Cooldown `json:"cooldown,omitempty"`
	// Ended is the runs whose lease was given back since the last listing began.
	Ended []Ended `json:"ended,omitempty"`
}

// Ended is a run whose lease was given back: its box is gone, and may be in
// the last listing still.
type Ended struct {
	Run       string `json:"run"`
	VCPU      int    `json:"vcpu"`
	MemoryMiB int    `json:"mib"`
	At        Stamp  `json:"at"`
}

// Cooldown is the wait after a guard took a lease back.
type Cooldown struct {
	// OpenSince is since when every guard has been open; zero while one is not.
	OpenSince Stamp `json:"open_since"`
	// OpenBeforeS is how long they were open in earlier stretches, since the
	// take-back or since a guard outside boxes.spared_by last was not.
	OpenBeforeS float64 `json:"open_before_s"`
}

// Lease is room held for one box.
type Lease struct {
	ID         string `json:"id"`
	Holder     string `json:"holder"`
	Run        string `json:"run"` // the holder's last part: its box's run id
	VCPU       int    `json:"vcpu"`
	MemoryMiB  int    `json:"mib"`
	TTLS       int    `json:"ttl"`
	Seq        int    `json:"seq"` // the leases' order, whatever the clock did: a later one has a higher number
	Granted    Stamp  `json:"granted"`
	Expires    Stamp  `json:"expires"`
	WantedBack Stamp  `json:"revoked"` // when it was wanted back; zero while it is not
	WantedFor  string `json:"wanted_for,omitempty"`
}

func (l Lease) size() Amount { return Amount{l.MemoryMiB, l.VCPU} }

// usable is why a lease read from a file cannot be used, nil when it can.
func (l Lease) usable(id string) error {
	switch {
	case l.ID != id || !leaseID.MatchString(id):
		return errors.New("bad id")
	case l.Holder == "":
		return errors.New("no holder")
	case l.VCPU <= 0 || l.MemoryMiB <= 0 || l.TTLS <= 0:
		return errors.New("vcpu, mib and ttl must be over 0")
	case l.Seq < 0:
		return errors.New("seq must not be under 0")
	case l.Granted.IsZero() || l.Expires.IsZero():
		return errors.New("no granted or expires time")
	}
	return nil
}

var leaseID = regexp.MustCompile(`^[0-9a-f]{16}$`)

// clone is s with its own maps and slices, so a change to one is not a
// change to the other.
func (s State) clone() State {
	s.Leases = maps.Clone(s.Leases)
	if s.Leases == nil {
		s.Leases = map[string]Lease{}
	}
	if s.Cooldown != nil {
		cd := *s.Cooldown
		s.Cooldown = &cd
	}
	s.Ended = append([]Ended(nil), s.Ended...)
	return s
}

// end drops a lease and remembers its run.
func (s *State) end(l Lease, now time.Time) {
	delete(s.Leases, l.ID)
	if l.Run != "" {
		s.Ended = append(s.Ended, Ended{Run: l.Run, VCPU: l.VCPU, MemoryMiB: l.MemoryMiB, At: stampOf(now)})
	}
}

// oldest is the leases in the order they were granted.
func (s State) oldest() []Lease {
	return slices.SortedFunc(maps.Values(s.Leases), func(a, b Lease) int {
		return cmp.Or(cmp.Compare(a.Seq, b.Seq), a.Granted.Compare(b.Granted.Time), cmp.Compare(a.ID, b.ID))
	})
}

// nextSeq is the number of a lease granted now.
func (s State) nextSeq() int {
	last := 0
	for _, l := range s.Leases {
		last = max(last, l.Seq)
	}
	return last + 1
}

// number gives the leases without a number one, by grant time and after all
// that have one: a controller that numbers leases does it to every lease it
// reads, so one without came later.
func (s State) number() {
	for _, l := range s.oldest() { // those without sort first
		if l.Seq == 0 {
			l.Seq = s.nextSeq()
			s.Leases[l.ID] = l
		}
	}
}

// Stamp is a time in the lease file: Unix seconds with a fraction, null for
// none. It is whole milliseconds, which a JSON number keeps exactly.
type Stamp struct{ time.Time }

func stampOf(t time.Time) Stamp { return Stamp{time.UnixMilli(t.UnixMilli()).UTC()} }

// notAfter is s, or now when s is later.
func (s Stamp) notAfter(now time.Time) Stamp {
	if s.After(now) {
		return stampOf(now)
	}
	return s
}

func (s Stamp) MarshalJSON() ([]byte, error) {
	if s.IsZero() {
		return []byte("null"), nil
	}
	return json.Marshal(float64(s.UnixMilli()) / 1000)
}

func (s *Stamp) UnmarshalJSON(b []byte) error {
	var v *float64
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*s = Stamp{}
	if v == nil {
		return nil
	}
	if ms := math.Round(*v * 1000); ms > 0 && ms < 1<<53 {
		*s = stampOf(time.UnixMilli(int64(ms)))
		return nil
	}
	return fmt.Errorf("%v is no time", *v)
}

// marksKey holds Marks in the lease file. It is no lease id, so a
// controller that only knows leases skips it.
const marksKey = "controller"

func (s State) encode() ([]byte, error) {
	doc := map[string]any{marksKey: s.Marks}
	for id, l := range s.Leases {
		doc[id] = l
	}
	return json.MarshalIndent(doc, "", " ")
}

// decodeState reads a lease file. An entry that is no whole lease is left
// out and named in dropped: its box still counts in Usage.
func decodeState(b []byte) (s State, dropped []string, err error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(b, &doc); err != nil {
		return State{}, nil, err
	}
	if doc == nil {
		return State{}, nil, errors.New("not an object")
	}
	s.Leases = map[string]Lease{}
	for id, raw := range doc {
		if id == marksKey {
			if err := json.Unmarshal(raw, &s.Marks); err != nil {
				return State{}, nil, fmt.Errorf("%s: %w", marksKey, err)
			}
			continue
		}
		var l Lease
		err := json.Unmarshal(raw, &l)
		if err == nil {
			err = l.usable(id)
		}
		if err != nil {
			dropped = append(dropped, fmt.Sprintf("%s: %v", id, err))
			continue
		}
		s.Leases[id] = l
	}
	s.number()
	slices.Sort(dropped)
	return s, dropped, nil
}

// Store is the lease file, owned by one controller at a time. The file is
// one JSON object, replaced whole at every change:
//
//	{
//	  "0123456789abcdef": {            // 16 lower-case hex digits, the lease's id
//	    "id": "0123456789abcdef",
//	    "holder": "zm:target/run1",
//	    "run": "run1",                 // the holder's last part, or null
//	    "vcpu": 2, "mib": 4096,
//	    "ttl": 120,                    // seconds, as last asked for
//	    "seq": 1,                      // the leases' order, oldest first
//	    "granted": 1893456000.25,      // times are Unix seconds
//	    "expires": 1893456120.25,
//	    "revoked": null,               // or when it was wanted back
//	    "wanted_for": "..."            // why, when it was
//	  },
//	  "controller": {                  // what State keeps besides the leases
//	    "guards_past": ["net"],
//	    "last_reclaim": null, "others_open_since": null,
//	    "cooldown": {"open_since": null, "open_before_s": 0},
//	    "ended": [{"run": "run0", "vcpu": 2, "mib": 4096, "at": 1893456000}]
//	  }
//	}
//
// A file of leases alone reads too: "controller", "wanted_for" and "seq" may
// be missing, and a reader that knows only the leases may ignore them. Leases
// without "seq" are taken in the order of "granted".
type Store struct {
	path    string
	saved   string
	release func() // nil once closed
}

// OpenStore takes the lease file at path for this process and reads it; a
// missing file is an empty State. Its directory must exist. The lock is
// path+".lock", because a replaced file cannot carry one. A file that cannot
// be read is an error, never an empty State: starting without it would
// forget what was wanted back and hand the same room out again. That the
// file can be replaced is only known at the first Save.
func OpenStore(path string) (st *Store, s State, dropped []string, err error) {
	release, err := config.LockFile(filepath.Dir(path), filepath.Base(path)+".lock", func(pid string) error {
		return fmt.Errorf("another admission controller (pid %s) owns %s", pid, path)
	})
	if err != nil {
		return nil, State{}, nil, err
	}
	defer func() {
		if err != nil {
			release()
		}
	}()
	s = State{Leases: map[string]Lease{}}
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, State{}, nil, err
	default:
		if s, dropped, err = decodeState(b); err != nil {
			return nil, State{}, nil, fmt.Errorf("lease file %s: %w", path, err)
		}
	}
	return &Store{path: path, release: release}, s, dropped, nil
}

var errClosed = errors.New("the lease file is closed")

// Save replaces the file, when s differs from what it holds. After Close it
// is an error: the file may be another controller's by then.
func (st *Store) Save(s State) error {
	if st.closed() {
		return errClosed
	}
	b, err := s.encode()
	if err != nil {
		return err
	}
	if string(b) == st.saved {
		return nil
	}
	if err := atomicfile.WritePrivate(st.path, b); err != nil {
		return err
	}
	st.saved = string(b)
	return nil
}

// Close gives the file up.
func (st *Store) Close() {
	if !st.closed() {
		st.release()
		st.release = nil
	}
}

func (st *Store) closed() bool { return st.release == nil }

// runOf is a holder's run id: what follows its last slash, "" without one.
func runOf(holder string) string {
	i := strings.LastIndexByte(holder, '/')
	if i < 0 {
		return ""
	}
	return holder[i+1:]
}

package ui

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tracklines/tui/internal/api"
	"github.com/tracklines/tui/internal/config"
	"github.com/tracklines/tui/internal/desktop"
	"github.com/tracklines/tui/internal/drafts"
	"github.com/tracklines/tui/internal/help"
	"github.com/tracklines/tui/internal/i18n"
	"github.com/tracklines/tui/internal/update"
	"github.com/tracklines/tui/internal/usage"
)

// Colors are the terminal's own ANSI ones, so the TUI wears whatever Omarchy theme is active.
var (
	accent  = lipgloss.NewStyle().Foreground(lipgloss.Color("4")).Bold(true)
	bold    = lipgloss.NewStyle().Bold(true)
	muted   = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	warn    = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	ok      = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	picked  = lipgloss.NewStyle().Reverse(true)
	urgency = map[string]lipgloss.Style{"urgent": warn.Bold(true), "high": lipgloss.NewStyle().Foreground(lipgloss.Color("3")), "low": muted}
)

// view is one screen: it loads what it shows, handles its keys and draws itself. The app keeps a
// stack of them; esc goes back down it, reloading the screen underneath.
type view interface {
	load(a *app) tea.Cmd
	update(a *app, msg tea.Msg) (view, tea.Cmd)
	render(a *app) string
	help() string
	typing() bool // taking text, so 1/2/3, / and q are letters, not navigation
}

// app is the whole TUI: tabs (My work, Mentions, Projects) each starting a stack of screens.
type app struct {
	api           *Client
	stack         []view
	tab           int
	width, height int
	status        string
	loading       bool
	away          bool // the terminal isn't focused: no background refreshes (TL-649)
	people        map[string]string
	weeks         *api.WorkWeeks // nil until loaded: the default week
	me            string
	latest        *update.Release // a newer release than this one, when there is
	updated       string          // the release just installed: restart to use it
	usage         usage.Projects
	drafts        drafts.Store      // comments and edits that didn't reach the server (TL-599)
	favourites    []usage.Favourite // tabs 3–5: the projects you open most (TL-477)
	help          *help.Store       // the help answers, kept up to date in the background (TL-657)
	desktop       desktop.Notifier  // new notifications on the desktop too (TL-886)
	unread        int               // the header's count
	unreadSeen    int               // the count the list was last fetched at; -1: fetch it next time
	noticesSince  string            // the desktop has been told about everything up to here (RFC 3339)
	failed        string            // the tag of the last load that failed, so its screen says so (TL-924)
}

type (
	pushMsg    struct{ v view }
	replaceMsg struct {
		v      view
		status string // shown over the new view, when set
	}
	popMsg struct{ status string } // back, saying what happened
	// loadedMsg is a screen's data arriving; tag says whose, so a screen that's been left ignores it
	loadedMsg struct {
		tag  string
		data any
		err  error
	}
	statusMsg struct {
		text string
		err  error
		what string // a change that failed ("Couldn’t move TL-9"); empty: a read
	}
	keptMsg struct{ d drafts.Draft } // a send failed; keep its draft
	sentMsg struct {                 // a draft's change reached the server
		kind, ticket, status string
		pop                  bool // leave the screen it was sent from
	}
	peopleMsg struct {
		people map[string]string
		me     string
	}
	weeksMsg struct{ weeks api.WorkWeeks } // the working weeks, for timeboxes (TL-704)
)

func newApp(api *Client) *app {
	a := &app{api: api, usage: usage.Load(), drafts: drafts.Load(), desktop: newDesktop(), unreadSeen: -1,
		noticesSince: time.Now().UTC().Format(time.RFC3339)} // only what arrives from now on goes to the desktop
	dir, _ := config.StateDir() // ponytail: no state dir, no cache: the baked answers, then the API's
	a.help = help.Open(i18n.Lang(), dir)
	a.favourites = a.usage.Top(3)
	if n := len(a.drafts); n > 0 {
		msg := F("%d unsent drafts", n)
		if n == 1 {
			msg = T("1 unsent draft")
		}
		a.status = warn.Render(msg) + muted.Render(" · "+T("D to see them"))
	}
	a.stack = []view{a.tabView(0)}
	return a
}

// tabs are My work, Projects, and then your most used projects (TL-477).
func (a *app) tabs() []string {
	out := []string{T("My work"), T("Projects")}
	for _, f := range a.favourites {
		out = append(out, cut(f.Name, 18))
	}
	return out
}

// helpLine is v's keys, with "1–5 tabs" as the tabs there are (TL-925).
// ponytail: the catalogs keep "1–5" as it is; a %d in every help line when one doesn't.
func (a *app) helpLine(v view) string {
	return strings.Replace(v.help(), "1–5", fmt.Sprintf("1–%d", len(a.tabs())), 1)
}

func (a *app) tabView(i int) view {
	switch {
	case i == 1:
		return &projectsView{}
	case i >= 2:
		f := a.favourites[i-2]
		return &projectView{id: f.ID}
	}
	return newHome()
}

func (a *app) top() view { return a.stack[len(a.stack)-1] }

// closer is a screen that has something to tidy up when it's left (following a session: leave it).
type closer interface{ close(a *app) tea.Cmd }

// leaving runs the close of each screen about to go (the top n).
func (a *app) leaving(n int) tea.Cmd {
	var cmds []tea.Cmd
	for _, v := range a.stack[max(0, len(a.stack)-n):] {
		if c, isCloser := v.(closer); isCloser {
			cmds = append(cmds, c.close(a))
		}
	}
	return tea.Batch(cmds...)
}

type latestMsg update.Release

// refreshEvery: like the website (lib/use-auto-refresh.ts), the screen you're on reloads in the
// background this often, and at once when the terminal is focused again (TL-649).
const refreshEvery = time.Minute

type refreshTick struct{}

func refreshLater() tea.Cmd {
	return tea.Tick(refreshEvery, func(time.Time) tea.Msg { return refreshTick{} })
}

// refresh reloads the screen you're on, quietly, if it's one that shows shared data and you're not
// typing on it; never on forms, moves or comments, and not while another load is on its way.
func (a *app) refresh() tea.Cmd {
	v := a.top()
	if a.away || a.loading || v.typing() {
		return nil
	}
	switch v.(type) {
	case *homeView, *listView, *projectsView, *projectView, *boardView, *ticketView, *historyView, *notificationsView:
		return v.load(a)
	}
	return nil
}

func (a *app) Init() tea.Cmd {
	a.loading = true
	return tea.Batch(a.top().load(a), a.checkUpdate(), refreshLater(), a.fetchHelp(), a.pollNotices(), noticesLater(), func() tea.Msg {
		p, me, _ := a.api.People(context.Background()) // ponytail: without names, comments show ids; not worth an error
		return peopleMsg{p, me}
	}, func() tea.Msg {
		w, err := a.api.WorkingWeek(context.Background())
		if err != nil {
			return nil // the default week, until next time
		}
		return weeksMsg{w}
	}, func() tea.Msg {
		ps, err := a.api.Priorities(context.Background())
		if err != nil || len(ps) == 0 {
			return nil // an older backend: the four we ship with
		}
		keys := make(prioritiesMsg, len(ps))
		for i, p := range ps {
			keys[i] = p.Key
		}
		return keys
	})
}

// prioritiesMsg is the backend's priority levels, most urgent first (TL-848).
type prioritiesMsg []string

// checkUpdate looks for a newer release, quietly: no network, no answer, nothing shown.
func (a *app) checkUpdate() tea.Cmd {
	if !update.IsRelease(version) || !updateCheck {
		return nil
	}
	return func() tea.Msg {
		r, err := update.Latest(context.Background(), http.DefaultClient)
		if err != nil || !update.Newer(r.Tag, version) {
			return nil
		}
		return latestMsg(r)
	}
}

// fetch runs f off the UI and hands its result back tagged for the screen that asked.
func fetch(tag string, f func(context.Context) (any, error)) tea.Cmd {
	return func() tea.Msg {
		data, err := f(context.Background())
		return loadedMsg{tag, data, err}
	}
}

// act runs a change and says how it went (done, or what failed); the screen reloads after.
func act(done, failed string, f func(context.Context) error) tea.Cmd {
	return func() tea.Msg { return statusMsg{done, f(context.Background()), failed} }
}

func msgOf(m tea.Msg) tea.Cmd { return func() tea.Msg { return m } }

// loadFailed is what a screen whose data hasn't arrived shows: nothing while it's on its way, and once
// its load (tag) has failed, that it did and r tries again, like a failed search; the error itself is
// in the status line (TL-924).
func loadFailed(a *app, tag string) string {
	if a.failed != tag {
		return ""
	}
	return warn.Render(T("Couldn’t load this")) + muted.Render(" · "+T("r to try again")) + "\n"
}

func (a *app) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		a.width, a.height = msg.Width, msg.Height
	case peopleMsg:
		a.people, a.me = msg.people, msg.me
		for _, screen := range a.stack {
			switch v := screen.(type) {
			case *listView:
				if v.allItems != nil {
					v.applyFilters(a)
				}
			case *homeView:
				for _, list := range v.sections {
					if list.allItems != nil {
						list.applyFilters(a)
					}
				}
			}
		}
		return a, nil
	case weeksMsg:
		a.weeks = &msg.weeks
		return a, nil
	case prioritiesMsg:
		priorities = msg // ponytail: one list for the whole TUI, set once at start
		return a, nil
	case refreshTick:
		if a.away {
			return a, refreshLater()
		}
		return a, tea.Batch(refreshLater(), a.refresh(), a.fetchHelp())
	case noticeTick: // even while away: the desktop still hears about new ones
		return a, tea.Batch(noticesLater(), a.pollNotices())
	case noticesMsg:
		return a, a.notices(msg)
	case urgentShownMsg:
		if msg.err != nil {
			a.unreadSeen = -1 // try again on the next look
			return a, nil
		}
		if _, already := a.top().(*notificationsView); already {
			return a, a.top().load(a)
		}
		return a, msgOf(pushMsg{&notificationsView{}})
	case helpUpdatedMsg:
		return a, nil // the help screen, if it's showing, redraws with them
	case tea.BlurMsg:
		a.away = true
		return a, nil
	case tea.FocusMsg:
		a.away = false
		return a, a.refresh()
	case latestMsg:
		r := update.Release(msg)
		a.latest = &r
		return a, nil
	case pushMsg:
		a.stack = append(a.stack, msg.v)
		a.status, a.loading, a.failed = "", true, ""
		return a, msg.v.load(a)
	case replaceMsg:
		a.stack[len(a.stack)-1] = msg.v
		a.loading, a.failed = true, ""
		if msg.status != "" {
			a.status = msg.status
		}
		return a, msg.v.load(a)
	case popMsg:
		var bye tea.Cmd
		if len(a.stack) > 1 {
			bye = a.leaving(1)
			a.stack = a.stack[:len(a.stack)-1]
		}
		a.status, a.loading = msg.status, true
		return a, tea.Batch(bye, a.top().load(a))
	case loadedMsg:
		a.loading = false
		if msg.err != nil {
			a.status, a.failed = failure(T("Couldn’t load this"), msg.err, false), msg.tag
			if f, isFollow := a.top().(*followView); isFollow && f.tag() == msg.tag {
				return a, msgOf(popMsg{a.status}) // the session ended (or went): back, saying so
			}
			return a, nil
		}
	case keptMsg: // a send failed: the text is kept, to send again when asked
		a.drafts.Put(msg.d)
		a.loading = false
		a.status = warn.Render(msg.d.Error) + muted.Render(" · "+T("kept as a draft: D to see drafts"))
		if msg.d.Conflict {
			a.status = warn.Render(F("%s changed since your edit: open it and e to compare, nothing was overwritten", msg.d.Key))
		}
	case sentMsg:
		a.drafts.Remove(msg.kind, msg.ticket)
		if msg.pop {
			return a, msgOf(popMsg{ok.Render(msg.status)})
		}
		a.loading, a.status = false, ok.Render(msg.status)
	case statusMsg:
		if msg.err != nil {
			what, write := msg.what, msg.what != ""
			if !write {
				what = T("Couldn’t load this")
			}
			a.loading, a.status = false, failure(what, msg.err, write)
			return a, nil
		}
		a.status, a.loading = ok.Render(msg.text), true
		return a, a.top().load(a) // show it as it is now
	case tea.KeyPressMsg:
		if msg.String() == "ctrl+c" {
			return a, a.quit()
		}
		if !a.top().typing() {
			if cmd, handled := a.filterShortcut(msg.String()); handled {
				return a, cmd
			}
			switch k := msg.String(); k {
			case "q": // like lazygit: back out of a screen, and quit only from the top one
				if len(a.stack) > 1 {
					return a, msgOf(popMsg{})
				}
				return a, tea.Quit
			case "Q": // quit from anywhere
				return a, a.quit()
			case "1", "2", "3", "4", "5":
				i := int(k[0] - '1')
				if i >= len(a.tabs()) {
					break
				}
				bye := a.leaving(len(a.stack))
				a.tab = i
				if i < 2 { // the project tabs reorder here, never while you're on one of them
					a.favourites = a.usage.Top(3)
				}
				a.stack = []view{a.tabView(a.tab)}
				a.status, a.loading = "", true
				return a, tea.Batch(bye, a.top().load(a))
			case "/":
				q := ""
				if l, isList := a.top().(*listView); isList {
					q = l.query
				}
				return a, msgOf(pushMsg{newSearch(q)})
			case "?":
				if _, already := a.top().(*aboutView); !already {
					return a, msgOf(pushMsg{&aboutView{screenKeys: a.helpLine(a.top())}})
				}
			case "D": // unsent comments and edits
				if _, already := a.top().(*draftsView); !already {
					return a, msgOf(pushMsg{&draftsView{sending: map[string]bool{}}})
				}
			case "N": // notifications (TL-886)
				if _, already := a.top().(*notificationsView); !already {
					return a, msgOf(pushMsg{&notificationsView{}})
				}
			case "t": // go to a ticket by its key
				return a, msgOf(pushMsg{newGoto()})
			case "esc", "backspace":
				if len(a.stack) > 1 {
					return a, msgOf(popMsg{})
				}
			}
		}
	}
	v, cmd := a.top().update(a, msg)
	a.stack[len(a.stack)-1] = v
	return a, cmd
}

func (a *app) View() tea.View {
	var head []string
	for i, t := range a.tabs() {
		label := fmt.Sprintf(" %d %s ", i+1, t)
		if i == a.tab {
			label = picked.Render(label)
		}
		head = append(head, label)
	}
	foot := muted.Render(a.helpLine(a.top()))
	if a.loading {
		foot = muted.Render(T("Loading…")+"  ") + foot
	} else if a.status != "" {
		foot = a.status + "\n" + foot
	}
	if a.unread > 0 {
		head = append(head, accent.Render(" "+F("N %d unread", a.unread)))
	}
	if a.latest != nil {
		head = append(head, ok.Render(" "+F("%s is out · ? to update", a.latest.Tag)))
	}
	// lines are cut to the window and the keys wrapped to it, so the terminal never wraps a line the gap
	// below didn't count, pushing the footer off screen; in a window too short for both, the body's end
	// goes (TL-924)
	body := fit(strings.Join(head, " ")+"\n\n"+strings.TrimRight(a.top().render(a), "\n"), a.width)
	if a.width > 0 {
		foot = ansi.Wrap(foot, a.width, "")
	}
	if over := lipgloss.Height(body) + lipgloss.Height(foot) - a.height; a.height > 0 && over > 0 {
		ls := strings.Split(body, "\n")
		body = strings.Join(ls[:max(1, len(ls)-over)], "\n")
	}
	// the footer sits on the window's last lines, not wherever the screen happens to end (TL-523)
	gap := max(1, a.height-lipgloss.Height(body)-lipgloss.Height(foot)+1)
	v := tea.NewView(body + strings.Repeat("\n", gap) + foot)
	v.AltScreen = true
	v.ReportFocus = true
	return v
}

// quit leaves any session being followed first (briefly: quitting mustn't hang), then quits.
func (a *app) quit() tea.Cmd {
	for _, v := range a.stack {
		if f, isFollow := v.(*followView); isFollow {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = a.api.Leave(ctx, f.kind, f.id)
			cancel()
		}
	}
	return tea.Quit
}

// rows is how many lines a screen's body can use.
func (a *app) rows() int { return max(3, a.height-6) }

// name is a person's name, as the web app shows it (frontend lib/people.ts): someone no longer in
// the org is a "Former member" (TL-607), "A teammate" until the people list arrives; agent and
// integration keys are what was recorded, a generated agent key name ("claude-482193") the agent.
func (a *app) name(id string) string {
	if n, ok := a.people[id]; ok {
		if n == "You" { // the API calls the viewer that, in English
			return T("You")
		}
		return n
	}
	switch {
	case id == "legacy":
		return T("Imported")
	case !strings.HasPrefix(id, "user_"):
		if m := generatedAgent.FindStringSubmatch(id); m != nil {
			if m[1] == "agent" {
				return T("AI agent")
			}
			return strings.ToUpper(m[1][:1]) + m[1][1:]
		}
		return id
	case a.people == nil:
		return T("A teammate")
	}
	return T("Former member")
}

var generatedAgent = regexp.MustCompile(`^(claude|codex|cursor|copilot|gemini|agent)-\d{6}$`)

func priority(p string) string {
	if s, ok := urgency[p]; ok {
		return s.Render(T(p))
	}
	return T(p)
}

// timeboxLabel renders a spike's timebox as "1d 4h" (TL-502); "" when it isn't set.
func timeboxLabel(days, hours *int) string {
	var parts []string
	if days != nil && *days > 0 {
		parts = append(parts, F("%dd", *days))
	}
	if hours != nil && *hours > 0 {
		parts = append(parts, F("%dh", *hours))
	}
	return strings.Join(parts, " ")
}

// Business-hours timebox tracking (TL-506): same spec as the web helper (lib/ticket/timebox.ts), in the
// project's working week (TL-510, TL-704; Mon–Fri 09:00–17:00 unless set) in the local timezone. A
// timebox day is one working day.

// week is a project's working week: its own, else the org's, else the default.
func (a *app) week(project string) api.WorkWeek {
	if a.weeks == nil {
		return api.DefaultWeek()
	}
	if w, ok := a.weeks.Projects[project]; ok {
		return w
	}
	if len(a.weeks.Org.Days) == 0 {
		return api.DefaultWeek()
	}
	return a.weeks.Org
}

func dayHours(w api.WorkWeek) int { return (w.To - w.From) / 60 }

func intp(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// businessMinutesBetween: minutes of [start, end] inside the week's working hours (in start's location).
func businessMinutesBetween(start, end time.Time, w api.WorkWeek) int {
	if !end.After(start) {
		return 0
	}
	total := 0.0
	day := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, start.Location())
	for i := 0; i < 4000 && !day.After(end); i++ {
		if slices.Contains(w.Days, int(day.Weekday())) {
			ws := day.Add(time.Duration(w.From) * time.Minute)
			we := day.Add(time.Duration(w.To) * time.Minute)
			os, oe := ws, we
			if start.After(os) {
				os = start
			}
			if end.Before(oe) {
				oe = end
			}
			if oe.After(os) {
				total += oe.Sub(os).Minutes()
			}
		}
		day = day.AddDate(0, 0, 1)
	}
	return int(total + 0.5)
}

// timeboxMeta renders a spike's timebox for the detail meta line: "timebox 1d 4h", plus the live
// business-hours state once In Progress ("· 3h left" / "· over by 1h" / "· within, 2h spare").
func timeboxMeta(t *Ticket, now time.Time, w api.WorkWeek) string {
	label := timeboxLabel(t.TimeboxDays, t.TimeboxHours)
	if label == "" {
		return ""
	}
	out := F("timebox %s", label)
	if t.StartedAt == nil { // not In Progress yet
		return out
	}
	start, err := time.Parse(time.RFC3339, *t.StartedAt)
	if err != nil {
		return out
	}
	end := now
	if t.DoneAt != nil {
		if d, err := time.Parse(time.RFC3339, *t.DoneAt); err == nil {
			end = d
		}
	}
	budget := (intp(t.TimeboxDays)*dayHours(w) + intp(t.TimeboxHours)) * 60
	elapsed := businessMinutesBetween(start.Local(), end.Local(), w)
	remaining := budget - elapsed
	switch {
	case remaining < 0:
		return out + " · " + F("over by %s", formatDuration(-remaining, w))
	case t.DoneAt != nil:
		return out + " · " + F("within, %s spare", formatDuration(remaining, w))
	default:
		return out + " · " + F("%s left", formatDuration(remaining, w))
	}
}

// formatDuration: business minutes as "2d 1h" / "3h" / "45m" (a day = one working day of the week).
func formatDuration(mins int, w api.WorkWeek) string {
	if mins < 0 {
		mins = 0
	}
	per := max(1, dayHours(w))
	d := mins / 60 / per
	h := (mins / 60) % per
	m := mins % 60
	var parts []string
	if d > 0 {
		parts = append(parts, F("%dd", d))
	}
	if h > 0 {
		parts = append(parts, F("%dh", h))
	}
	if m > 0 && d == 0 {
		parts = append(parts, F("%dm", m))
	}
	if len(parts) == 0 {
		return F("%dm", 0)
	}
	return strings.Join(parts, " ")
}

// where is "Board · Column", or "Backlog".
func where(t Ticket) string {
	if t.BoardName == nil {
		return T("Backlog")
	}
	if t.ColumnName == nil {
		return *t.BoardName
	}
	return *t.BoardName + " · " + *t.ColumnName
}

// day is "2026-10-20" from an RFC 3339 time, in local time like when (TL-924).
func day(ts string) string {
	if t, err := time.Parse(time.RFC3339, ts); err == nil {
		return t.Local().Format(time.DateOnly)
	}
	if len(ts) >= 10 {
		return ts[:10]
	}
	return ts
}

func wrap(s string, width int) string {
	if width <= 4 {
		return s
	}
	return lipgloss.NewStyle().Width(width - 2).Render(s)
}

// fit cuts each of s's lines to width cells, styles and all; width 0 (not known yet) leaves them.
func fit(s string, width int) string {
	if width <= 0 {
		return s
	}
	ls := strings.Split(s, "\n")
	for i, l := range ls {
		ls[i] = ansi.Truncate(l, width, "…")
	}
	return strings.Join(ls, "\n")
}

// cut shortens s to n cells, with an ellipsis.
func cut(s string, n int) string {
	if n <= 1 || lipgloss.Width(s) <= n {
		return s
	}
	r := []rune(s)
	for len(r) > 0 && lipgloss.Width(string(r)) > n-1 {
		r = r[:len(r)-1]
	}
	return string(r) + "…"
}

// offset is the first row shown, so the cursor stays on screen in a list taller than rows.
func offset(n, cursor, rows int) int {
	if rows < 1 || n <= rows {
		return 0
	}
	return min(max(cursor-rows+1, 0), n-rows)
}

// step moves a cursor by d within n items.
func step(cursor, d, n int) int { return min(max(cursor+d, 0), max(n-1, 0)) }

// cursorKeys moves a list cursor with vim keys; true when the key was one of them.
func cursorKeys(k string, cursor *int, n int) bool {
	switch k {
	case "j", "down":
		*cursor = step(*cursor, 1, n)
	case "k", "up":
		*cursor = step(*cursor, -1, n)
	case "g", "home":
		*cursor = 0
	case "G", "end":
		*cursor = max(n-1, 0)
	default:
		return false
	}
	return true
}

// lines draws a list of rows with the cursor's highlighted, scrolled to keep it in view.
func lines(rows []string, cursor, height int) string {
	o := offset(len(rows), cursor, height)
	end := min(len(rows), o+height)
	var b strings.Builder
	for i := o; i < end; i++ {
		if i == cursor {
			b.WriteString(picked.Render(rows[i]) + "\n")
		} else {
			b.WriteString(rows[i] + "\n")
		}
	}
	return b.String()
}

// daysUntil is whole days from now's local day to due (YYYY-MM-DD); negative once it's past (TL-640).
func daysUntil(due string, now time.Time) (int, bool) {
	at, err := time.Parse(time.DateOnly, due)
	if err != nil {
		return 0, false
	}
	today, _ := time.Parse(time.DateOnly, now.Format(time.DateOnly))
	return int(at.Sub(today).Hours() / 24), true
}

// dueText counts a due date down by day, as the web app does: "due in 3 days", "due tomorrow",
// "due today", "2 days overdue".
func dueText(due string, now time.Time) string {
	d, ok := daysUntil(due, now)
	switch {
	case !ok:
		return ""
	case d < -1:
		return F("%d days overdue", -d)
	case d == -1:
		return T("1 day overdue")
	case d == 0:
		return T("due today")
	case d == 1:
		return T("due tomorrow")
	}
	return F("due in %d days", d)
}

// dueBadge is a ticket's due countdown, styled: red once overdue, highlighted today and tomorrow;
// "" without a date or once it's done.
func dueBadge(t *Ticket, now time.Time) string {
	if t.DueDate == nil || t.Done {
		return ""
	}
	d, ok := daysUntil(*t.DueDate, now)
	switch {
	case !ok:
		return ""
	case d < 0:
		return warn.Render(dueText(*t.DueDate, now))
	case d <= 1:
		return accent.Render(dueText(*t.DueDate, now))
	}
	return muted.Render(dueText(*t.DueDate, now))
}

// flagMark marks a ticket that needs a flags.gg flag (TL-793): red when flags.gg refused something.
func flagMark(t *Ticket) string {
	if t.FlagError != nil {
		return warn.Render("⚑")
	}
	return muted.Render("⚑")
}

// flagLine is a ticket's flag on its page: its name, then where it's on, off or not yet; what flags.gg
// last refused; "" when it doesn't need one.
func flagLine(t *Ticket, f *TicketFlag) string {
	if !t.NeedsFlag {
		return ""
	}
	name := ""
	if t.FlagName != nil {
		name = *t.FlagName
	}
	line := F("Flag %s", accent.Render(name))
	if f == nil {
		line += muted.Render(" · " + T("made when it goes onto a board"))
	} else {
		var envs []string
		for _, e := range f.Environments {
			switch {
			case !e.Present:
				envs = append(envs, muted.Render(F("%s not yet", e.Name)))
			case e.Enabled:
				envs = append(envs, ok.Render(F("%s on", e.Name)))
			default:
				envs = append(envs, F("%s off", e.Name))
			}
		}
		line += " · " + strings.Join(envs, " · ")
	}
	if t.FlagError != nil {
		line += "\n" + warn.Render(F("flags.gg: %s", *t.FlagError))
	}
	return line
}

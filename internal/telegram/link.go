package telegram

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// LinkStore keeps a user's private chat for bot alerts (the accounts DB).
type LinkStore interface {
	SetTelegramLink(userID, chatID int64) error
}

// UpdatesClient is the slice of the Bot API the linker reads with.
type UpdatesClient interface {
	GetUpdates(ctx context.Context, offset int64, timeoutS int) ([]Update, error)
	GetMe(ctx context.Context) (string, error)
}

// LinkCodeTTL is how long a Connect Telegram code works.
const LinkCodeTTL = 10 * time.Minute

const (
	linkPollTimeoutS = 10               // getUpdates long poll (below the client's 15 s HTTP timeout)
	linkRetryWait    = 5 * time.Second  // after a failed getUpdates; doubled after each further failure
	linkRetryMax     = 60 * time.Second // the longest wait after failures
	linkConflictWait = 30 * time.Second // after a 409: another getUpdates reader, or a webhook, holds this bot
	// linkReplyEvery: one chat gets at most one answer this often (anyone can message the bot); the answer to a valid
	// /start <code> is always sent.
	linkReplyEvery = 30 * time.Minute
	// linkRepliedMax: above this many remembered chats, the ones answered more than linkReplyEvery ago are forgotten.
	linkRepliedMax = 1000
)

// The linker's one-line answers in a private chat, in Czech like every Telegram text (the app's page names stay as the
// app shows them: Bots › Settings).
const (
	linkedText     = "Propojeno: upozornění SureBetter botů budou chodit sem."
	badCodeText    = "Tento odkaz už vypršel. Otevři SureBetter › Bots › Settings a propoj Telegram znovu."
	saveFailedText = "Propojení se nepovedlo, zkus to prosím znovu."
	onlyAlertsText = "Tento bot posílá jen upozornění ze SureBetteru."
)

// LinkAnswers is the linker's answers (connected, expired link, save failed, any other message), for the gateway's
// review test of every Telegram text.
func LinkAnswers() []string { return []string{linkedText, badCodeText, saveFailedText, onlyAlertsText} }

type linkCode struct {
	userID  int64
	expires time.Time
}

// Linker links users' private chats for bot alerts: the app gets a one-time code (NewCode) and opens
// t.me/<bot>?start=<code>; the bot's updates are read with getUpdates long polling (one reader, no webhook), and a
// private-chat "/start <code>" with a valid code stores the link. Group messages are ignored; any other private
// message gets a one-line answer. Codes live in memory only.
type Linker struct {
	client UpdatesClient
	out    enqueuer
	store  LinkStore
	now    func() time.Time
	sleep  func(context.Context, time.Duration) error

	mu       sync.Mutex
	codes    map[string]linkCode
	replied  map[int64]time.Time // chat → its last throttled answer
	username string
	offset   int64 // next update id (Run's goroutine only)
}

func NewLinker(c UpdatesClient, out enqueuer, store LinkStore) *Linker {
	return &Linker{client: c, out: out, store: store, now: time.Now, sleep: sleepCtx, codes: map[string]linkCode{},
		replied: map[int64]time.Time{}}
}

// NewCode makes a one-time code (32 hex) for userID, valid LinkCodeTTL; the user's older code and expired codes stop
// working.
func (l *Linker) NewCode(userID int64) (string, time.Time) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	code := hex.EncodeToString(b)
	now := l.now()
	exp := now.Add(LinkCodeTTL)
	l.mu.Lock()
	for c, lc := range l.codes {
		if lc.userID == userID || !now.Before(lc.expires) {
			delete(l.codes, c)
		}
	}
	l.codes[code] = linkCode{userID: userID, expires: exp}
	l.mu.Unlock()
	return code, exp
}

// take uses up code; ok is false when it is unknown or expired.
func (l *Linker) take(code string) (linkCode, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	lc, ok := l.codes[code]
	if !ok {
		return linkCode{}, false
	}
	delete(l.codes, code)
	return lc, l.now().Before(lc.expires)
}

// BotUsername is the bot's username (getMe, kept after the first success).
func (l *Linker) BotUsername(ctx context.Context) (string, error) {
	l.mu.Lock()
	u := l.username
	l.mu.Unlock()
	if u != "" {
		return u, nil
	}
	u, err := l.client.GetMe(ctx)
	if err != nil {
		return "", err
	}
	if u == "" {
		return "", errors.New("telegram getMe: no username")
	}
	l.mu.Lock()
	l.username = u
	l.mu.Unlock()
	return u, nil
}

// Run reads the bot's updates until ctx ends.
func (l *Linker) Run(ctx context.Context) {
	backoff := linkRetryWait
	for ctx.Err() == nil {
		err := l.pollOnce(ctx)
		if err == nil {
			backoff = linkRetryWait
			continue
		}
		if ctx.Err() != nil {
			return
		}
		wait := backoff
		backoff = min(2*backoff, linkRetryMax)
		var ae *APIError
		if errors.As(err, &ae) && ae.Code == 409 {
			wait = linkConflictWait
			log.Warn().Err(err).Msg("telegram: another getUpdates reader or a webhook holds this bot; alert links wait")
		} else {
			log.Warn().Err(err).Msg("telegram getUpdates failed")
		}
		if l.sleep(ctx, wait) != nil {
			return
		}
	}
}

// pollOnce reads one batch of updates and handles them.
func (l *Linker) pollOnce(ctx context.Context) error {
	ups, err := l.client.GetUpdates(ctx, l.offset, linkPollTimeoutS)
	if err != nil {
		return err
	}
	for _, u := range ups {
		if u.UpdateID >= l.offset {
			l.offset = u.UpdateID + 1
		}
		l.handle(u)
	}
	return nil
}

// handle answers one update: a private "/start <code>" links (or says the link expired), any other private message
// (a bare /start included) gets onlyAlertsText, and everything else is ignored. Only the answers to a valid code go
// as alerts; the others are low-priority replies, at most one per chat per linkReplyEvery.
func (l *Linker) handle(u Update) {
	m := u.Message
	if m == nil || m.Chat.Type != "private" {
		return
	}
	text := strings.TrimSpace(m.Text)
	rest, isStart := strings.CutPrefix(text, "/start")
	code := strings.TrimSpace(rest)
	if !isStart || (rest != "" && rest[0] != ' ') || code == "" {
		l.replyLimited(m.Chat.ID, onlyAlertsText)
		return
	}
	lc, ok := l.take(code)
	if !ok {
		l.replyLimited(m.Chat.ID, badCodeText)
		return
	}
	if err := l.store.SetTelegramLink(lc.userID, m.Chat.ID); err != nil {
		log.Error().Err(err).Int64("user", lc.userID).Msg("telegram link save failed")
		l.reply(m.Chat.ID, saveFailedText)
		return
	}
	log.Info().Int64("user", lc.userID).Msg("telegram alerts linked")
	l.reply(m.Chat.ID, linkedText)
}

// reply answers a valid /start <code> (linked, or the save failed): always sent, as an alert.
func (l *Linker) reply(chatID int64, text string) {
	l.out.Enqueue(Job{Kind: JobAlert, ChatID: chatID, Text: text})
}

// replyLimited answers anything else: a low-priority JobReply, unless chatID got one in the last linkReplyEvery.
func (l *Linker) replyLimited(chatID int64, text string) {
	now := l.now()
	l.mu.Lock()
	if last, ok := l.replied[chatID]; ok && now.Sub(last) < linkReplyEvery {
		l.mu.Unlock()
		return
	}
	if len(l.replied) >= linkRepliedMax {
		for c, at := range l.replied {
			if now.Sub(at) >= linkReplyEvery {
				delete(l.replied, c)
			}
		}
	}
	l.replied[chatID] = now
	l.mu.Unlock()
	l.out.Enqueue(Job{Kind: JobReply, ChatID: chatID, Text: text})
}

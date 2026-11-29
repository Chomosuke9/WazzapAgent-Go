package policy

import (
	"context"
	"errors"
	"math/rand"
	"sync"
	"sync/atomic"

	"github.com/Chomosuke9/WazzapAgent-Go/internal/agent"
	"github.com/Chomosuke9/WazzapAgent-Go/internal/conversation"
	"github.com/Chomosuke9/WazzapAgent-Go/internal/identity"
)

type ConfigReader interface {
	Load(context.Context, agent.Key) (agent.ConfigSnapshot, error)
}

type ChatAccess interface {
	IsChatAllowlisted(context.Context, agent.Key) (bool, error)
	HumanAccessReader
}

// FixedGate is the deliberately narrow text-conversation policy. It never
// delegates authority to senderRef, prompt content, or model output.
type FixedGate struct {
	policyID      identity.PolicyID
	revision      uint64
	configs       ConfigReader
	chats         ChatAccess
	authority     ChatAuthorityReader
	assistantName string
	enabled       atomic.Bool

	// judge backs the smart trigger. It only stands in for a mention: the
	// sender's permission is still checked as for any other message.
	judge   ResponseJudge
	judgeMu sync.Mutex
	judged  map[identity.InvocationID]bool

	// roll drives the idle trigger's chance; tests replace it.
	roll func() float64
}

// ResponseJudge decides whether a group message that matched no other
// trigger is still worth a response.
type ResponseJudge interface {
	ShouldRespond(context.Context, conversation.IncomingMessage, agent.ConfigSnapshot) (bool, error)
}

// maxJudged bounds the remembered judgments. A message is checked again when
// its batch starts, a few seconds after it was queued, so only recent ones
// need to be kept.
const maxJudged = 1024

func NewFixedGate(policyID identity.PolicyID, revision uint64, configs ConfigReader, chats ChatAccess, authority ChatAuthorityReader, assistantName string, enabled bool) (*FixedGate, error) {
	if policyID.IsZero() || revision == 0 || configs == nil || chats == nil || authority == nil {
		return nil, agent.NewError(agent.ErrorInvalidArgument, "create fixed policy", errors.New("policy reference and stores are required"))
	}
	gate := &FixedGate{policyID: policyID, revision: revision, configs: configs, chats: chats, authority: authority, assistantName: assistantName, roll: rand.Float64}
	gate.enabled.Store(enabled)
	return gate, nil
}

// SetIdleRoll replaces the idle trigger's chance source. A roll returns a
// number in [0, 1); the default is random.
func (gate *FixedGate) SetIdleRoll(roll func() float64) {
	if roll == nil {
		roll = func() float64 { return 1 }
	}
	gate.roll = roll
}

// SetResponseJudge enables the smart trigger for chats that turn it on. With
// no judge the trigger never matches.
func (gate *FixedGate) SetResponseJudge(judge ResponseJudge) { gate.judge = judge }

func (gate *FixedGate) SetEnabled(enabled bool) { gate.enabled.Store(enabled) }
func (gate *FixedGate) Enabled() bool           { return gate.enabled.Load() }

// AuthorizeInvocation authorizes a turn with one incoming message, or the
// chat's idle-trigger turn when message is nil. An idle turn has no message,
// sender, or trigger to check: the chat's stored settings asked for it, and
// effects are still rechecked when they run.
func (gate *FixedGate) AuthorizeInvocation(ctx context.Context, message *conversation.IncomingMessage, snapshot agent.ConfigSnapshot) error {
	if message == nil {
		if !gate.enabled.Load() {
			return agent.NewError(agent.ErrorPermissionDenied, "authorize invocation", errors.New("agent kill switch is disabled"))
		}
		return gate.requirePolicy(snapshot.Permission)
	}
	if !gate.enabled.Load() || message.FromMe || message.ChatKind == conversation.ChatStatus ||
		(message.ChatKind == conversation.ChatGroup && !gate.triggered(ctx, *message, snapshot)) {
		return agent.NewError(agent.ErrorPermissionDenied, "authorize invocation", errors.New("message is not eligible"))
	}
	principal, err := HumanPrincipal(*message)
	if err != nil {
		return err
	}
	return gate.authorizeHuman(ctx, principal, snapshot.Permission, false)
}

// NeedsDispatch reports whether the chat's settings ask for a turn this
// message does not provide, and its text: the idle trigger, when count
// messages have gone by since the Agent's last reply that woke none of the
// chat's triggers. A direct chat's messages always wake the Agent, so only
// groups count.
func (gate *FixedGate) NeedsDispatch(message conversation.IncomingMessage, snapshot agent.ConfigSnapshot, count int) (string, bool) {
	if !gate.enabled.Load() || message.FromMe || message.ChatKind != conversation.ChatGroup || count <= 0 {
		return "", false
	}
	due, _ := snapshot.Triggers.IdleDue(count, gate.roll())
	if !due {
		return "", false
	}
	return agent.IdleInstruction, true
}

// NeedsJudgment reports whether AuthorizeInvocation would have to ask the
// smart trigger's judge about message: an eligible group message that matched
// no other trigger and has not been judged yet.
func (gate *FixedGate) NeedsJudgment(message conversation.IncomingMessage, snapshot agent.ConfigSnapshot) bool {
	if !gate.enabled.Load() || message.FromMe || message.ChatKind != conversation.ChatGroup ||
		!snapshot.Triggers.Smart || gate.judge == nil ||
		snapshot.Triggers.Matches(message.MentionsBot, message.RepliedToBot, conversation.AuthoredText(message.Text), gate.assistantName) {
		return false
	}
	gate.judgeMu.Lock()
	_, seen := gate.judged[message.InvocationID]
	gate.judgeMu.Unlock()
	return !seen
}

func (gate *FixedGate) triggered(ctx context.Context, message conversation.IncomingMessage, snapshot agent.ConfigSnapshot) bool {
	if snapshot.Triggers.Matches(message.MentionsBot, message.RepliedToBot, conversation.AuthoredText(message.Text), gate.assistantName) {
		return true
	}
	if !snapshot.Triggers.Smart || gate.judge == nil {
		return false
	}
	gate.judgeMu.Lock()
	respond, seen := gate.judged[message.InvocationID]
	gate.judgeMu.Unlock()
	if seen {
		return respond
	}
	// A failed judgment counts as "no response" and is remembered like any
	// other: the message is skipped, as it would be without the smart
	// trigger, and never asked about again. Asking again would only pile more
	// work onto a judge that is already too slow to answer.
	respond, err := gate.judge.ShouldRespond(ctx, message, snapshot)
	if err != nil {
		respond = false
	}
	gate.judgeMu.Lock()
	if gate.judged == nil || len(gate.judged) >= maxJudged {
		gate.judged = make(map[identity.InvocationID]bool)
	}
	gate.judged[message.InvocationID] = respond
	gate.judgeMu.Unlock()
	return respond
}

// CommandPermissionFacts resolves the facts consumed by a command's
// declarative permission expression. Human facts come from the current
// durable participant/chat record plus the latest synchronized group snapshot. A
// model/bot invocation is represented by PrincipalModel and receives
// fromMe=true and the bot's current group-admin fact; it never receives the
// owner fact.
//
// The bool is intentionally explicit. Callers must not infer bot origin from
// a sender ID or from command text.
func (gate *FixedGate) CommandPermissionFacts(
	ctx context.Context,
	principal Principal,
	permission agent.PermissionConfig,
	fromMe bool,
) (PermissionFacts, error) {
	if !gate.enabled.Load() {
		return PermissionFacts{}, agent.NewError(agent.ErrorPermissionDenied, "resolve command permission facts", errors.New("agent kill switch is disabled"))
	}
	if err := principal.Validate(); err != nil {
		return PermissionFacts{}, err
	}
	if err := gate.requirePolicy(permission); err != nil {
		return PermissionFacts{}, err
	}

	switch principal.Kind {
	case PrincipalHuman:
		if fromMe {
			return PermissionFacts{}, agent.NewError(agent.ErrorPermissionDenied, "resolve command permission facts", errors.New("human principals cannot be marked as bot-originated"))
		}
		access, err := gate.chats.ReadHumanAccess(ctx, principal)
		if err != nil {
			if agent.IsCode(err, agent.ErrorNotFound) {
				return PermissionFacts{}, agent.NewError(agent.ErrorPermissionDenied, "read human command access", errors.New("principal is no longer current"))
			}
			return PermissionFacts{}, err
		}
		if err := access.Validate(); err != nil {
			return PermissionFacts{}, agent.NewError(agent.ErrorIntegrityFailure, "resolve human command permission facts", err)
		}
		if !access.Allowlisted || access.ChatKind == conversation.ChatStatus {
			return PermissionFacts{}, agent.NewError(agent.ErrorPermissionDenied, "resolve human command permission facts", errors.New("current chat policy denies principal"))
		}
		authority, err := gate.authority.ReadChatAuthority(ctx, principal)
		if err != nil {
			return PermissionFacts{}, err
		}
		if err := authority.Validate(); err != nil {
			return PermissionFacts{}, err
		}
		return PermissionFacts{
			IsOwner:    access.ConfiguredOwner,
			IsAdmin:    authority.ActorIsAdmin,
			BotIsAdmin: authority.BotIsAdmin,
			IsGroup:    authority.ChatKind == conversation.ChatGroup,
			IsPrivate:  authority.ChatKind == conversation.ChatDirect,
			FromMe:     false,
		}, nil

	case PrincipalModel:
		if !fromMe {
			return PermissionFacts{}, agent.NewError(agent.ErrorPermissionDenied, "resolve bot command permission facts", errors.New("model principals must be explicitly marked fromMe"))
		}
		current, err := gate.configs.Load(ctx, principal.Key())
		if err != nil {
			return PermissionFacts{}, err
		}
		if current.Permission != permission {
			return PermissionFacts{}, agent.NewError(agent.ErrorConflict, "resolve bot command permission facts", errors.New("command permission snapshot is stale"))
		}
		allowed, err := gate.chats.IsChatAllowlisted(ctx, principal.Key())
		if err != nil {
			return PermissionFacts{}, err
		}
		if !allowed {
			return PermissionFacts{}, agent.NewError(agent.ErrorPermissionDenied, "resolve bot command permission facts", errors.New("chat is not allowlisted"))
		}
		authority, err := gate.authority.ReadChatAuthority(ctx, principal)
		if err != nil {
			return PermissionFacts{}, err
		}
		if err := authority.Validate(); err != nil {
			return PermissionFacts{}, err
		}
		return PermissionFacts{
			IsOwner:    false,
			IsAdmin:    authority.BotIsAdmin,
			BotIsAdmin: authority.BotIsAdmin,
			IsGroup:    authority.ChatKind == conversation.ChatGroup,
			IsPrivate:  authority.ChatKind == conversation.ChatDirect,
			FromMe:     true,
		}, nil
	default:
		return PermissionFacts{}, agent.NewError(agent.ErrorPermissionDenied, "resolve command permission facts", errors.New("only human or model principals may dispatch commands"))
	}
}

// AuthorizeEffect is deliberately outside Agent. It reevaluates the durable
// policy and reads the synchronized group snapshot just before the native dispatcher
// crosses its boundary. Only a principal minted for this model invocation can
// use an opt-in model capability.
func (gate *FixedGate) AuthorizeEffect(ctx context.Context, request EffectAuthorization) error {
	if err := request.Validate(); err != nil {
		return err
	}
	if !gate.enabled.Load() {
		return agent.NewError(agent.ErrorPermissionDenied, "authorize effect", errors.New("model effect is not eligible"))
	}
	if request.Principal.Kind == PrincipalSystem {
		return gate.authorizeDesktopEffect(ctx, request)
	}
	if request.Principal.Kind != PrincipalModel {
		return agent.NewError(agent.ErrorPermissionDenied, "authorize effect", errors.New("effect principal is not eligible"))
	}
	allowed, err := gate.chats.IsChatAllowlisted(ctx, request.Key)
	if err != nil {
		return err
	}
	if !allowed {
		return agent.NewError(agent.ErrorPermissionDenied, "authorize effect", errors.New("chat is not allowlisted"))
	}
	snapshot, err := gate.configs.Load(ctx, request.Key)
	if err != nil {
		return err
	}
	if err := gate.requirePolicy(snapshot.Permission); err != nil {
		return err
	}
	if !snapshot.Permission.ModelToolCapabilities().Has(request.Capability) {
		return agent.NewError(agent.ErrorPermissionDenied, "authorize effect", errors.New("model capability is not currently granted"))
	}
	return nil
}

// authorizeDesktopEffect is reserved for explicit local UI actions. It does
// not grant model tools: the desktop verifies the transcript target, while the
// provider adapter rechecks group-admin authority before revoking another
// participant's message.
func (gate *FixedGate) authorizeDesktopEffect(ctx context.Context, request EffectAuthorization) error {
	if request.Capability != agent.CapabilityMessageDelete {
		return agent.NewError(agent.ErrorPermissionDenied, "authorize desktop effect", errors.New("desktop effect capability is not supported"))
	}
	allowed, err := gate.chats.IsChatAllowlisted(ctx, request.Key)
	if err != nil {
		return err
	}
	if !allowed {
		return agent.NewError(agent.ErrorPermissionDenied, "authorize desktop effect", errors.New("chat is not allowlisted"))
	}
	snapshot, err := gate.configs.Load(ctx, request.Key)
	if err != nil {
		return err
	}
	if err := gate.requirePolicy(snapshot.Permission); err != nil {
		return err
	}
	return nil
}

func (gate *FixedGate) AuthorizeSend(ctx context.Context, key agent.Key) error {
	if !gate.enabled.Load() {
		return agent.NewError(agent.ErrorPermissionDenied, "authorize send", errors.New("agent kill switch is disabled"))
	}
	allowed, err := gate.chats.IsChatAllowlisted(ctx, key)
	if err != nil {
		return err
	}
	if !allowed {
		return agent.NewError(agent.ErrorPermissionDenied, "authorize send", errors.New("chat is not allowlisted"))
	}
	snapshot, err := gate.configs.Load(ctx, key)
	if err != nil {
		return err
	}
	return gate.requirePolicy(snapshot.Permission)
}

// ModelCapabilities returns the policy-scoped tool set only after validating
// the immutable policy reference carried by the current config snapshot. The
// caller binds this set into one invocation digest; it is not a standing model
// role and is rechecked again by AuthorizeEffect before execution.
func (gate *FixedGate) ModelCapabilities(permission agent.PermissionConfig) (agent.CapabilitySet, error) {
	if err := gate.requirePolicy(permission); err != nil {
		return agent.CapabilitySet{}, err
	}
	return permission.ModelToolCapabilities(), nil
}

func (gate *FixedGate) requirePolicy(permission agent.PermissionConfig) error {
	if err := permission.Validate(); err != nil {
		return agent.NewError(agent.ErrorPermissionDenied, "authorize policy reference", err)
	}
	if permission.PolicyID != gate.policyID || permission.Revision != gate.revision {
		return agent.NewError(agent.ErrorPermissionDenied, "authorize policy reference", errors.New("unsupported policy revision"))
	}
	return nil
}

func (gate *FixedGate) authorizeHuman(ctx context.Context, principal Principal, permission agent.PermissionConfig, requiresOwner bool) error {
	if err := principal.Validate(); err != nil {
		return err
	}
	if err := gate.requirePolicy(permission); err != nil {
		return err
	}
	access, err := gate.chats.ReadHumanAccess(ctx, principal)
	if err != nil {
		if agent.IsCode(err, agent.ErrorNotFound) {
			return agent.NewError(agent.ErrorPermissionDenied, "read human command access", errors.New("principal is no longer current"))
		}
		return err
	}
	if err := access.Validate(); err != nil {
		return err
	}
	if !access.Allowlisted || access.ChatKind == conversation.ChatStatus || (requiresOwner && !access.ConfiguredOwner) {
		return agent.NewError(agent.ErrorPermissionDenied, "authorize human access", errors.New("current chat policy denies principal"))
	}
	return nil
}

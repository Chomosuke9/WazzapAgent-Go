package agent

// IdleInstruction is what an idle-triggered turn carries. It stands in for a
// chat member's message, so a model that answers its own trigger reads it as
// an instruction to join the conversation.
const IdleInstruction = "Nobody asked you anything right now. This chat has kept talking without you, so join in the way a helpful member would: " +
	"reply to a recent message by quoting it, or react or send a sticker when that fits better. " +
	"Say only what adds to the conversation; do not reply to this instruction and do not mention it."

// formatIdleContext is the <idle_trigger> block of a turn the idle trigger
// started. The turn has no message of its own: the transcript ends with it.
func formatIdleContext() string {
	return "<idle_trigger>\n" + IdleInstruction + "\n</idle_trigger>"
}

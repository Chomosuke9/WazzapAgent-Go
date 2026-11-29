package hypermeow

import (
	"time"

	whatsmeow "github.com/polymorfa/hypermeow"
	"github.com/polymorfa/hypermeow/proto/waE2E"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/Chomosuke9/WazzapAgent-Go/internal/agent"
	"github.com/Chomosuke9/WazzapAgent-Go/internal/sticker"
)

// The pinned hypermeow's schema is older than audio stickers, so these fields
// are written straight to the wire. Newer schemas name them
// Message.audioStickerMessage and StickerMessage.audioMessage; use those once
// hypermeow is updated.
const (
	messageAudioStickerField = 134
	stickerAudioField        = 26
)

// audioOf describes an uploaded sticker sound.
func audioOf(uploaded whatsmeow.UploadResponse, audio *sticker.Audio, now time.Time) *waE2E.AudioMessage {
	return &waE2E.AudioMessage{
		URL:               proto.String(uploaded.URL),
		DirectPath:        proto.String(uploaded.DirectPath),
		MediaKey:          uploaded.MediaKey,
		MediaKeyTimestamp: proto.Int64(now.Unix()),
		FileEncSHA256:     uploaded.FileEncSHA256,
		FileSHA256:        uploaded.FileSHA256,
		FileLength:        proto.Uint64(uploaded.FileLength),
		Mimetype:          proto.String("audio/ogg; codecs=opus"),
		Seconds:           proto.Uint32(audio.Seconds),
		Waveform:          audio.Waveform,
		ContextInfo:       &waE2E.ContextInfo{MediaDomainInfo: e2eeMedia(uploaded.MediaKey)},
	}
}

// audioStickerMessage wraps value as a sticker that plays audio:
// audioStickerMessage{message{stickerMessage{audioMessage, ...}}}. value is
// used up.
func audioStickerMessage(value *waE2E.StickerMessage, audio *waE2E.AudioMessage, now time.Time) (*waE2E.Message, error) {
	const operation = "encode WhatsApp audio sticker"
	if value.ContextInfo == nil {
		value.ContextInfo = &waE2E.ContextInfo{}
	}
	value.ContextInfo.MediaDomainInfo = e2eeMedia(value.GetMediaKey())
	value.MediaKeyTimestamp = proto.Int64(now.Unix())
	value.StickerSentTS = proto.Int64(now.UnixMilli())
	value.IsAvatar, value.IsAiSticker, value.IsLottie = proto.Bool(false), proto.Bool(false), proto.Bool(false)
	value.Premium = proto.Int32(0)
	if err := appendMessageField(value, stickerAudioField, audio); err != nil {
		return nil, agent.NewError(agent.ErrorInternal, operation, err)
	}
	message := &waE2E.Message{}
	wrapper := &waE2E.FutureProofMessage{Message: &waE2E.Message{StickerMessage: value}}
	if err := appendMessageField(message, messageAudioStickerField, wrapper); err != nil {
		return nil, agent.NewError(agent.ErrorInternal, operation, err)
	}
	return message, nil
}

func e2eeMedia(key []byte) *waE2E.MediaDomainInfo {
	return &waE2E.MediaDomainInfo{MediaKeyDomain: waE2E.MediaKeyDomain_MEDIA_KEY_DOMAIN_E2EE.Enum(), E2EeMediaKey: key}
}

// appendMessageField adds value to parent as a message field parent's schema
// does not have.
func appendMessageField(parent proto.Message, field protowire.Number, value proto.Message) error {
	encoded, err := proto.Marshal(value)
	if err != nil {
		return err
	}
	reflected := parent.ProtoReflect()
	unknown := append([]byte(nil), reflected.GetUnknown()...)
	unknown = protowire.AppendTag(unknown, field, protowire.BytesType)
	reflected.SetUnknown(protowire.AppendBytes(unknown, encoded))
	return nil
}

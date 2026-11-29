package hypermeow

import (
	"bytes"
	"testing"
	"time"

	whatsmeow "github.com/polymorfa/hypermeow"
	"github.com/polymorfa/hypermeow/proto/waE2E"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/Chomosuke9/WazzapAgent-Go/internal/sticker"
)

// messageField decodes the one message field number of encoded into target.
func messageField(t *testing.T, encoded []byte, number protowire.Number, target proto.Message) {
	t.Helper()
	for len(encoded) > 0 {
		field, kind, size := protowire.ConsumeTag(encoded)
		if size < 0 {
			t.Fatal(protowire.ParseError(size))
		}
		encoded = encoded[size:]
		size = protowire.ConsumeFieldValue(field, kind, encoded)
		if size < 0 {
			t.Fatal(protowire.ParseError(size))
		}
		if field == number {
			value, _ := protowire.ConsumeBytes(encoded)
			if err := proto.Unmarshal(value, target); err != nil {
				t.Fatal(err)
			}
			return
		}
		encoded = encoded[size:]
	}
	t.Fatalf("field %d is missing", number)
}

func TestAudioStickerMessageWrapsStickerAndSound(t *testing.T) {
	now := time.Unix(1795604193, 0)
	sound := audioOf(whatsmeow.UploadResponse{DirectPath: "/sound", MediaKey: []byte("sound key"), FileLength: 7},
		&sticker.Audio{Seconds: 6, Waveform: []byte{1, 2}}, now)
	message, err := audioStickerMessage(&waE2E.StickerMessage{
		DirectPath: proto.String("/sticker"), MediaKey: []byte("sticker key"), IsAnimated: proto.Bool(true),
		ContextInfo: &waE2E.ContextInfo{StanzaID: proto.String("quoted")},
	}, sound, now)
	if err != nil {
		t.Fatal(err)
	}
	// Other own devices get a copy inside another message; nothing may be lost.
	encoded, err := proto.Marshal(proto.Clone(message))
	if err != nil {
		t.Fatal(err)
	}
	wrapper, audio := &waE2E.FutureProofMessage{}, &waE2E.AudioMessage{}
	messageField(t, encoded, messageAudioStickerField, wrapper)
	value := wrapper.GetMessage().GetStickerMessage()
	if value.GetDirectPath() != "/sticker" || !value.GetIsAnimated() || value.GetContextInfo().GetStanzaID() != "quoted" ||
		!bytes.Equal(value.GetContextInfo().GetMediaDomainInfo().GetE2EeMediaKey(), []byte("sticker key")) || value.GetStickerSentTS() != now.UnixMilli() {
		t.Fatalf("sticker = %v", value)
	}
	encoded, err = proto.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	messageField(t, encoded, stickerAudioField, audio)
	if audio.GetDirectPath() != "/sound" || audio.GetSeconds() != 6 || audio.GetMimetype() != "audio/ogg; codecs=opus" || audio.GetPTT() ||
		!bytes.Equal(audio.GetContextInfo().GetMediaDomainInfo().GetE2EeMediaKey(), []byte("sound key")) {
		t.Fatalf("audio = %v", audio)
	}
}

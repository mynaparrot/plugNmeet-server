package insightsservice

import (
	"encoding/binary"
	"errors"
	"strings"
	"sync"

	mediasdk "github.com/livekit/media-sdk"
)

const (
	// learnerSpeechSampleRate is the rate of the participant audio the agent receives.
	learnerSpeechSampleRate = 16000
	// learnerSpeechPreRollSamples keeps 300 ms of audio from before speech starts,
	// so the first consonants of the utterance survive.
	learnerSpeechPreRollSamples = 4800
	// learnerSpeechPeakThreshold is the peak amplitude that counts as speech.
	learnerSpeechPeakThreshold = 350
	// learnerSpeechMaxSamples caps one clip at 15 seconds.
	learnerSpeechMaxSamples = 240_000
	// learnerSpeechTrailingSilenceSamples is how much silence after the last
	// speech frame is kept, so dead microphone time does not bloat the clip.
	learnerSpeechTrailingSilenceSamples = 6400
	// learnerSpeechMinSamples rejects a clip too short to judge (100 ms).
	learnerSpeechMinSamples = 1600
)

// errLearnerSpeechTooShort reports an utterance that is not worth judging yet.
var errLearnerSpeechTooShort = errors.New("only a fraction of a second of participant speech was captured; ask the participant to say the word or phrase again and then evaluate")

// learnerSpeechBuffer keeps the participant's latest utterance, so the speech
// evaluation tool can hand the examiner the audio of the turn just ended.
type learnerSpeechBuffer struct {
	mu sync.Mutex
	// preRoll always holds the last learnerSpeechPreRollSamples samples.
	preRoll []int16
	// utterance is the clip of the current turn, seeded with the pre-roll.
	utterance []int16
	// speechLen is len(utterance) at the last speech frame, so trailing silence can be dropped without losing the speech before it.
	speechLen int
	silence   int
	capturing bool
	// resetOnNextSpeech starts a fresh clip: the agent finished its turn, so whatever the participant says next is a new utterance.
	resetOnNextSpeech bool
	// speakerID is the participant the current clip was captured from.
	speakerID string
}

// add feeds one participant frame into the clip.
func (b *learnerSpeechBuffer) add(userID string, sample mediasdk.PCM16Sample) {
	if len(sample) == 0 {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	speech := isSpeechFrame(sample)
	// The first utterance of the session starts a clip too, so a provider that
	// never reports a turn end still captures the participant.
	if speech && (b.resetOnNextSpeech || len(b.utterance) == 0) {
		b.utterance = append(b.utterance[:0], b.preRoll...)
		b.speechLen = 0
		b.silence = 0
		b.capturing = true
		b.resetOnNextSpeech = false
		b.speakerID = strings.TrimSpace(userID)
	}
	b.appendPreRoll(sample)

	if !b.capturing {
		return
	}
	if speech {
		if u := strings.TrimSpace(userID); u != "" {
			b.speakerID = u
		}
		b.appendSample(sample)
		b.speechLen = len(b.utterance)
		b.silence = 0
		return
	}
	// Keep a little silence as natural pacing, then drop the rest. Slicing here
	// would cut a pause between two words of the same utterance short, so the
	// trim happens in wav() once the turn is over.
	if b.silence < learnerSpeechTrailingSilenceSamples {
		remaining := learnerSpeechTrailingSilenceSamples - b.silence
		chunk := sample
		if len(chunk) > remaining {
			chunk = chunk[:remaining]
		}
		b.appendSample(chunk)
		b.silence += len(chunk)
	}
}

// onTurnComplete marks the next speech as a new utterance.
func (b *learnerSpeechBuffer) onTurnComplete() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.resetOnNextSpeech = true
}

// wav returns the captured clip as a mono 16 kHz PCM16 RIFF/WAVE buffer, plus the participant it belongs to.
func (b *learnerSpeechBuffer) wav() ([]byte, string, error) {
	b.mu.Lock()
	// Trim the silence after the last spoken frame, keeping the pauses inside
	// the utterance.
	limit := min(b.speechLen, len(b.utterance))
	samples := append([]int16(nil), b.utterance[:limit]...)
	speakerID := b.speakerID
	b.mu.Unlock()

	if len(samples) < learnerSpeechMinSamples {
		return nil, "", errLearnerSpeechTooShort
	}

	return encodePCM16WAV(samples, learnerSpeechSampleRate), speakerID, nil
}

func (b *learnerSpeechBuffer) appendPreRoll(sample mediasdk.PCM16Sample) {
	b.preRoll = append(b.preRoll, sample...)
	if extra := len(b.preRoll) - learnerSpeechPreRollSamples; extra > 0 {
		b.preRoll = append(b.preRoll[:0], b.preRoll[extra:]...)
	}
}

func (b *learnerSpeechBuffer) appendSample(sample mediasdk.PCM16Sample) {
	b.utterance = append(b.utterance, sample...)
	if extra := len(b.utterance) - learnerSpeechMaxSamples; extra > 0 {
		// Keep the latest 15 seconds; the earlier part of a long utterance is
		// the least useful for judging a word or phrase.
		b.utterance = append(b.utterance[:0], b.utterance[extra:]...)
		// speechLen indexes from the start of utterance, so the dropped front
		// moves it back by the same amount.
		b.speechLen = max(0, b.speechLen-extra)
	}
}

// isSpeechFrame reports whether the frame rises above the noise floor.
func isSpeechFrame(sample mediasdk.PCM16Sample) bool {
	for _, v := range sample {
		if v >= learnerSpeechPeakThreshold || v <= -learnerSpeechPeakThreshold {
			return true
		}
	}

	return false
}

// encodePCM16WAV writes the 44-byte RIFF/WAVE header plus the samples.
func encodePCM16WAV(samples []int16, sampleRate int) []byte {
	const headerSize = 44
	dataSize := len(samples) * 2
	out := make([]byte, headerSize+dataSize)

	copy(out[0:], "RIFF")
	binary.LittleEndian.PutUint32(out[4:], uint32(headerSize-8+dataSize))
	copy(out[8:], "WAVE")
	copy(out[12:], "fmt ")
	binary.LittleEndian.PutUint32(out[16:], 16) // fmt chunk size
	binary.LittleEndian.PutUint16(out[20:], 1)  // PCM
	binary.LittleEndian.PutUint16(out[22:], 1)  // mono
	binary.LittleEndian.PutUint32(out[24:], uint32(sampleRate))
	binary.LittleEndian.PutUint32(out[28:], uint32(sampleRate*2)) // byte rate
	binary.LittleEndian.PutUint16(out[32:], 2)                    // block align
	binary.LittleEndian.PutUint16(out[34:], 16)                   // bits per sample
	copy(out[36:], "data")
	binary.LittleEndian.PutUint32(out[40:], uint32(dataSize))

	for i, v := range samples {
		binary.LittleEndian.PutUint16(out[headerSize+i*2:], uint16(v))
	}

	return out
}

// LatestUserSpeechWAV returns the participant's latest utterance as a mono 16 kHz WAV,
// which the speech evaluation tool sends to the examiner model, plus the participant it was captured from.
func (a *AIAgent) LatestUserSpeechWAV() ([]byte, string, error) {
	return a.speech.wav()
}

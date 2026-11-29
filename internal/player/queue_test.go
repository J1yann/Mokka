package player

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
)

func TestQueuePositions(t *testing.T) {
	p := &Player{queue: []track{{id: "a"}, {id: "b"}, {id: "c"}}}
	p.reorderQueue("move", []string{"1", "3"})
	p.reorderQueue("remove", []string{"2"})
	got := []string{p.queue[0].id, p.queue[1].id}
	if !slices.Equal(got, []string{"b", "a"}) {
		t.Fatalf("queue is %v, want [b a]", got)
	}
	p.reorderQueue("move", []string{"1", "3"})
	if p.queue[0].id != "b" {
		t.Fatal("invalid position changed queue")
	}
}

func TestPlayThenSkip(t *testing.T) {
	for _, tc := range []struct {
		name    string
		queued  int
		playing bool
		skip    bool
	}{
		{"current track", 0, true, true},
		{"waiting track keeps its place", 1, true, true},
		{"full queue keeps current track", 25, true, false},
		{"idle starts requested track", 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			channel := snowflake.ID(3)
			p := &Player{
				ctx: context.Background(), guild: 1, channel: channel, running: true, cancel: cancel,
				client: &bot.Client{Caches: cache.New(cache.WithCaches(cache.FlagVoiceStates))},
				queue:  make([]track, tc.queued),
			}
			if tc.playing {
				p.current = track{id: "current", cardID: "card"}
			}
			if tc.queued > 0 {
				p.queue[0] = track{id: "already queued"}
			}
			p.client.Caches.AddVoiceState(discord.VoiceState{GuildID: 1, UserID: 2, ChannelID: &channel})
			const video = "dQw4w9WgXcQ"
			message, _ := p.Command("play && skip", "https://youtu.be/"+video, 2, 4)
			if got := errors.Is(context.Cause(ctx), errTrackSkipped); got != tc.skip {
				t.Fatalf("skipped = %t, want %t, response %q", got, tc.skip, message)
			}
			if tc.queued == 25 {
				if len(p.queue) != 25 || message != "The queue is full." {
					t.Fatalf("request changed the full queue: %q", message)
				}
				return
			}
			if len(p.queue) != tc.queued+1 || p.queue[tc.queued].id != video {
				t.Fatalf("request was not appended: %q", message)
			}
			if tc.queued > 0 && p.queue[0].id != "already queued" {
				t.Fatal("request changed the front of the queue")
			}
		})
	}
}

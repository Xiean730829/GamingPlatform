package story

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func TestStoryContinuationReservationAndSoloDemo(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "stories.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	store, err := NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	theme := &Theme{ID: "forest", GameID: "story-relay", Title: "forest"}
	if err := store.CreateTheme(ctx, theme); err != nil {
		t.Fatal(err)
	}
	first, err := store.CreateStory(ctx, theme, &AppendRequest{PlayerID: "A", PlayerName: "A", ClipID: "clip-a", Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	id := first.Story.ID
	if _, err := store.MatchStory(ctx, &MatchRequest{ThemeID: "forest", PlayerID: "A"}); !errors.Is(err, ErrNoAvailableStory) {
		t.Fatalf("ordinary match must exclude own story: %v", err)
	}
	matched, err := store.MatchStory(ctx, &MatchRequest{ThemeID: "forest", PlayerID: "A", AllowSelf: true})
	if err != nil || matched.Story.ID != id {
		t.Fatalf("solo match: %+v %v", matched, err)
	}
	if err := store.ClaimStory(ctx, id, "A", 1); err != nil {
		t.Fatal(err)
	}
	_, err = store.AppendSegment(ctx, &AppendRequest{StoryID: id, PlayerID: "B", ClipID: "clip-b", Text: "wrong", ExpectVersion: 1})
	if !errors.Is(err, ErrStoryLocked) {
		t.Fatalf("unreserved append: %v", err)
	}
	segment := &AppendRequest{StoryID: id, PlayerID: "A", PlayerName: "A", ClipID: "clip-a2", Text: "second", ExpectVersion: 1, AllowSelf: true}
	updated, err := store.AppendSegment(ctx, segment)
	if err != nil {
		t.Fatal(err)
	}
	if len(updated.Segments) != 2 || updated.Segments[0].ClipID != "clip-a" || updated.Segments[1].ClipID != "clip-a2" {
		t.Fatalf("story order: %+v", updated.Segments)
	}
	retry, err := store.AppendSegment(ctx, segment)
	if err != nil || len(retry.Segments) != 2 {
		t.Fatalf("retry must not duplicate: %+v %v", retry, err)
	}
	other, err := store.MatchStory(ctx, &MatchRequest{ThemeID: "forest", PlayerID: "B"})
	if err != nil || other.Story.ID != id {
		t.Fatalf("other player match: %+v %v", other, err)
	}
}

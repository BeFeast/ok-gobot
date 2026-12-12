package bot

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/jpeg"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/telebot.v4"

	"ok-gobot/internal/ai"
)

func testPhoto(fileID string) []byte {
	photo := image.NewRGBA(image.Rect(0, 0, 1, 1))
	switch fileID {
	case "first":
		photo.Set(0, 0, color.White)
	case "second":
		photo.Set(0, 0, color.Black)
	case "third":
		photo.Set(0, 0, color.RGBA{G: 255, A: 255})
	}
	var buffer bytes.Buffer
	_ = jpeg.Encode(&buffer, photo, nil)
	return buffer.Bytes()
}

type photoRecordingClient struct {
	requests chan ai.ChatMessage
	started  chan struct{}
}

func (*photoRecordingClient) SupportsVision() bool { return true }

func (*photoRecordingClient) Complete(context.Context, []ai.Message) (string, error) {
	return "photos received", nil
}

func (client *photoRecordingClient) CompleteWithTools(ctx context.Context, messages []ai.ChatMessage, _ []ai.ToolDefinition) (*ai.ChatCompletionResponse, error) {
	if client.started != nil {
		client.started <- struct{}{}
	}
	select {
	case client.requests <- messages[len(messages)-1]:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return aiTextResponse("photos received"), nil
}

func TestPhotoTurnPreservesEveryImage(t *testing.T) {
	for _, groupID := range []string{"album", ""} {
		name := "album"
		if groupID == "" {
			name = "rapid standalone photos"
		}
		t.Run(name, func(t *testing.T) {
			telegram := newFakeTelegramAPI(t)
			client := &photoRecordingClient{requests: make(chan ai.ChatMessage, 4)}
			bot, _ := newHubTestBot(t, telegram, client, &blockingTool{name: "unused"})
			bot.debouncer.SetDelay(4242, 1500)
			t.Cleanup(bot.debouncer.Stop)
			t.Cleanup(bot.mediaGroupBuf.Stop)
			first := photoUpdate(100, groupID, "first", "compare these photos")
			second := photoUpdate(101, groupID, "second", "")
			if groupID != "" {
				first, second = second, first
			}
			for _, update := range []*fakeContext{first, second} {
				if err := bot.handlePhotoMessage(context.Background(), update); err != nil {
					t.Fatal(err)
				}
			}
			request := waitPhotoRequest(t, client)
			telegram.waitForText(t, "photos received", botIntegrationWait)
			waitForInterruptBotIdle(t, bot, 4242, botIntegrationWait)
			assertPhotoRequest(t, request)
		})
	}
}

func TestPhotoAlbumThreeImagesOutOfOrder(t *testing.T) {
	telegram := newFakeTelegramAPI(t)
	client := &photoRecordingClient{requests: make(chan ai.ChatMessage, 4)}
	bot, _ := newHubTestBot(t, telegram, client, &blockingTool{name: "unused"})
	t.Cleanup(bot.mediaGroupBuf.Stop)
	// Telegram may deliver album members out of message-id order.
	updates := []*fakeContext{
		photoUpdate(102, "trip-album", "third", ""),
		photoUpdate(100, "trip-album", "first", "three photo set"),
		photoUpdate(101, "trip-album", "second", ""),
	}
	for _, update := range updates {
		if err := bot.handlePhotoMessage(context.Background(), update); err != nil {
			t.Fatal(err)
		}
	}
	request := waitPhotoRequest(t, client)
	telegram.waitForText(t, "photos received", botIntegrationWait)
	waitForInterruptBotIdle(t, bot, 4242, botIntegrationWait)

	wantImages := []string{
		base64.StdEncoding.EncodeToString(testPhoto("first")),
		base64.StdEncoding.EncodeToString(testPhoto("second")),
		base64.StdEncoding.EncodeToString(testPhoto("third")),
	}
	var images []string
	for _, block := range request.ContentBlocks {
		if block.Type == "image" {
			images = append(images, block.Source.Data)
		}
	}
	if len(images) != 3 {
		t.Fatalf("model received %d images; want 3", len(images))
	}
	if !reflect.DeepEqual(images, wantImages) {
		t.Errorf("images not in message-id order: got %d blocks", len(images))
	}
	if !strings.Contains(request.Content, "three photo set") {
		t.Errorf("model lost caption: %q", request.Content)
	}
}

func TestPhotoAlbumCapsAndKeepsCaption(t *testing.T) {
	telegram := newFakeTelegramAPI(t)
	client := &photoRecordingClient{requests: make(chan ai.ChatMessage, 4)}
	bot, _ := newHubTestBot(t, telegram, client, &blockingTool{name: "unused"})
	t.Cleanup(bot.mediaGroupBuf.Stop)
	for id := mediaGroupMaxPhotos + 1; id >= 1; id-- {
		update := photoUpdate(id, "bounded-album", "second", "")
		if id == 1 {
			update.msg.Caption = "album caption"
		}
		if id == 2 {
			update.msg.Photo.FileSize = mediaGroupMaxBytes
		}
		if err := bot.handlePhotoMessage(context.Background(), update); err != nil {
			t.Fatal(err)
		}
	}
	request := waitPhotoRequest(t, client)
	telegram.waitForText(t, "Skipped 2 album photo(s)", botIntegrationWait)
	telegram.waitForText(t, "photos received", botIntegrationWait)
	waitForInterruptBotIdle(t, bot, 4242, botIntegrationWait)
	if got := photoCount(request); got != mediaGroupMaxPhotos-1 {
		t.Errorf("model received %d images; want %d within count and aggregate size limits", got, mediaGroupMaxPhotos-1)
	}
	if !strings.Contains(request.Content, "album caption") {
		t.Errorf("model lost album caption: %q", request.Content)
	}
	if _, _, err := bot.photoInput(photoUpdate(99, "", "second", "").msg, 1); err == nil {
		t.Error("download exceeding byte cap accepted despite absent size metadata")
	}
}

func TestPhotoAlbumKeyIncludesChat(t *testing.T) {
	buffer := NewMediaGroupBuffer()
	t.Cleanup(buffer.Stop)
	seen := make(chan []*telebot.Message, 2)
	first := photoUpdate(1, "album", "first", "").msg
	second := photoUpdate(2, "album", "second", "").msg
	second.Chat.ID++
	for _, message := range []*telebot.Message{first, second} {
		buffer.AddPhoto(message, true, func(messages []*telebot.Message, _ int) { seen <- messages })
	}
	chats := map[int64]bool{}
	for range 2 {
		select {
		case messages := <-seen:
			if len(messages) != 1 {
				t.Fatalf("separate chats shared one album: got %d messages", len(messages))
			}
			chats[messages[0].Chat.ID] = true
		case <-time.After(botIntegrationWait):
			t.Fatal("album did not flush")
		}
	}
	if !chats[first.Chat.ID] || !chats[second.Chat.ID] {
		t.Errorf("missing albums: %v", chats)
	}
}

func TestQueuedPhotosPreserveEveryImage(t *testing.T) {
	for _, mode := range []QueueMode{QueueCollect, QueueSteer} {
		t.Run(string(mode), func(t *testing.T) {
			telegram := newFakeTelegramAPI(t)
			client := &photoRecordingClient{requests: make(chan ai.ChatMessage), started: make(chan struct{}, 2)}
			bot, store := newHubTestBot(t, telegram, client, &blockingTool{name: "unused"})
			t.Cleanup(bot.debouncer.Stop)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if err := store.SetSessionOption(4242, "queue_mode", string(mode)); err != nil {
				t.Fatal(err)
			}
			text := &fakeContext{msg: &telebot.Message{ID: 99, Text: "hold this turn", Chat: &telebot.Chat{ID: 4242, Type: telebot.ChatPrivate}, Sender: &telebot.User{ID: 7}}}
			if err := bot.handleMessage(ctx, text); err != nil {
				t.Fatal(err)
			}
			select {
			case <-client.started:
			case <-time.After(botIntegrationWait):
				t.Fatal("first run did not start")
			}
			for _, update := range []*fakeContext{photoUpdate(100, "", "first", "compare these photos"), photoUpdate(101, "", "second", "")} {
				if err := bot.handlePhotoMessage(ctx, update); err != nil {
					t.Fatal(err)
				}
			}
			if depth := bot.queueManager.GetQueueDepth(4242); depth != 2 {
				t.Fatalf("queue depth = %d; want both photos", depth)
			}
			if request := waitPhotoRequest(t, client); photoCount(request) != 0 {
				t.Fatal("photos interrupted the first run")
			}
			assertPhotoRequest(t, waitPhotoRequest(t, client))
			telegram.waitForRequest(t, "both replies sent", botIntegrationWait, func(req telegramRequest) bool {
				if !strings.Contains(req.Text, "photos received") {
					return false
				}
				count := 0
				for _, sent := range telegram.snapshotRequests() {
					if sent.Method == "sendRichMessage" && strings.Contains(sent.Text, "photos received") {
						count++
					}
				}
				return count == 2
			})
			waitForInterruptBotIdle(t, bot, 4242, botIntegrationWait)
		})
	}
}

func TestPhotoAlbumDownloadDoesNotBlockTextInterrupt(t *testing.T) {
	telegram := newFakeTelegramAPI(t)
	gettingFile := make(chan struct{})
	releaseFile := make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(releaseFile) })
	telegram.beforeResponse = func(req telegramRequest) {
		if req.Method == "getFile" {
			close(gettingFile)
			<-releaseFile
		}
	}
	bot, _, slow := newInterruptTestBot(t, telegram)
	t.Cleanup(bot.debouncer.Stop)
	t.Cleanup(bot.mediaGroupBuf.Stop)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	makeText := func(id int, text string) *fakeContext {
		message := photoUpdate(id, "", "", "")
		message.msg.Photo = nil
		message.msg.Text = text
		return message
	}
	if err := bot.handleMessage(ctx, makeText(100, "start slow tool")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-slow.started:
	case <-time.After(botIntegrationWait):
		t.Fatal("slow tool did not start")
	}
	if err := bot.handlePhotoMessage(ctx, photoUpdate(101, "pending-album", "first", "album caption")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gettingFile:
	case <-time.After(botIntegrationWait):
		t.Fatal("album did not begin downloading")
	}
	if err := bot.handleMessage(ctx, makeText(102, "interrupt now")); err != nil {
		t.Fatal(err)
	}
	telegram.waitForText(t, "Second message handled immediately.", botIntegrationWait)
	select {
	case <-slow.canceled:
	case <-time.After(botIntegrationWait):
		t.Fatal("text did not cancel the active run while album was pending")
	}
	waitForInterruptBotIdle(t, bot, 4242, botIntegrationWait)
	release.Do(func() { close(releaseFile) })
	telegram.waitForText(t, "1 image could not be processed", botIntegrationWait)
	waitForInterruptBotIdle(t, bot, 4242, botIntegrationWait)
}

func photoCount(request ai.ChatMessage) int {
	count := 0
	for _, block := range request.ContentBlocks {
		if block.Type == "image" {
			count++
		}
	}
	return count
}

func photoUpdate(id int, groupID, fileID, caption string) *fakeContext {
	return &fakeContext{msg: &telebot.Message{
		ID: id, AlbumID: groupID, Caption: caption,
		Chat: &telebot.Chat{ID: 4242, Type: telebot.ChatPrivate}, Sender: &telebot.User{ID: 7},
		Photo: &telebot.Photo{File: telebot.File{FileID: fileID}, Width: 1, Height: 1},
	}}
}

func waitPhotoRequest(t *testing.T, client *photoRecordingClient) ai.ChatMessage {
	t.Helper()
	select {
	case request := <-client.requests:
		return request
	case <-time.After(botIntegrationWait):
		t.Fatal("no model request")
		return ai.ChatMessage{}
	}
}

func assertPhotoRequest(t *testing.T, request ai.ChatMessage) {
	t.Helper()
	var images, texts []string
	for _, block := range request.ContentBlocks {
		switch block.Type {
		case "image":
			images = append(images, block.Source.Data)
		case "text":
			texts = append(texts, block.Text)
		}
	}
	want := []string{base64.StdEncoding.EncodeToString(testPhoto("first")), base64.StdEncoding.EncodeToString(testPhoto("second"))}
	if !reflect.DeepEqual(images, want) {
		t.Errorf("model received %d images; want both in message order", len(images))
	}
	if !strings.Contains(strings.Join(texts, "\n"), "compare these photos") {
		t.Errorf("model lost caption: %q", texts)
	}
}

func TestBuildVisionImageContent(t *testing.T) {
	t.Parallel()

	blocks := buildVisionImageContent([]byte("hello"), "image/jpeg", "caption")
	if len(blocks) != 2 {
		t.Fatalf("expected 2 blocks, got %d", len(blocks))
	}

	image := blocks[0]
	if image.Type != "image" {
		t.Fatalf("expected first block type image, got %q", image.Type)
	}
	if image.Source == nil {
		t.Fatal("expected image source")
	}
	if image.Source.Type != "base64" {
		t.Fatalf("expected source type base64, got %q", image.Source.Type)
	}
	if image.Source.MediaType != "image/jpeg" {
		t.Fatalf("expected media type image/jpeg, got %q", image.Source.MediaType)
	}
	if image.Source.Data != "aGVsbG8=" {
		t.Fatalf("unexpected base64 payload: %q", image.Source.Data)
	}

	text := blocks[1]
	if text.Type != "text" || text.Text != "caption" {
		t.Fatalf("unexpected text block: %+v", text)
	}
}

func TestBuildVisionImageContentEmptyData(t *testing.T) {
	t.Parallel()

	if got := buildVisionImageContent(nil, "image/jpeg", "caption"); got != nil {
		t.Fatalf("expected nil blocks for empty data, got %#v", got)
	}
}

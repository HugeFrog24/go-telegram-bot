package main

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// todaysRows are the shapes of the rows a Business conversation holds today
// (as at d02cfaa, before rows carried image labels or media notes), oldest
// first: a customer's text, photo and album, captioned and not, the bot's
// reply, the owner's message, another business's, the bot's row with images
// (defensive) and text with whitespace around it.
func todaysRows(b *Bot) []Message {
	k := shopChat
	user := func(text string) Message {
		return b.createMessage(k, customer.ID, customer.Username, "user", text, true)
	}
	text := user("hello there")
	photo := user("")
	photo.ImageFileIDs, photo.TelegramMessageID, photo.TelegramMessageIDs = []string{"file_solo"}, 11, []int{11}
	reply := b.createMessage(k, 0, "", "assistant", "a reply", false)
	reply.TelegramMessageID, reply.TelegramMessageIDs = 12, []int{12}
	owner := b.createMessage(k, testShopID, "shop", roleBusinessOwner, "owner says hi", false)
	owner.UserID, owner.Username, owner.TelegramMessageID = testShopID, "shop", 13
	album := user("compare these")
	album.ImageFileIDs, album.TelegramMessageID, album.TelegramMessageIDs = []string{"file_a", "file_b", "file_c"}, 14, []int{14, 15, 16}
	blank := user("   \n  ")
	blank.ImageFileIDs, blank.TelegramMessageID, blank.TelegramMessageIDs = []string{"file_x"}, 17, []int{17}
	peer := b.createMessage(k, 9009, "peer", rolePeerBusiness, "peer text", true)
	peer.TelegramMessageID = 18
	botImages := b.createMessage(k, 0, "", "assistant", "I see your screenshot", false)
	botImages.ImageFileIDs = []string{"file_should_be_ignored"}
	spaced := user("  trimmed  ")
	spaced.TelegramMessageID = 19
	uncaptioned := user("")
	uncaptioned.ImageFileIDs, uncaptioned.TelegramMessageIDs = []string{"file_d", "file_e"}, []int{20, 21}
	return []Message{text, photo, reply, owner, album, blank, peer, botImages, spaced, uncaptioned}
}

// todaysRequests stores todaysRows, reads them back as a memory's load does
// (loadChatHistory), and builds the request a turn would send from them:
// all of them, its last block an image; and all but the last, its last
// block text. Each is the JSON of the request's parameters, indented.
func todaysRequests(t *testing.T) [][]byte {
	t.Helper()
	b, _ := historyTestBot(t, nil)
	at := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	for i, row := range todaysRows(b) {
		row.Timestamp = at.Add(time.Duration(i) * time.Second)
		require.NoError(t, b.storeMessage(&row))
	}
	history := b.loadChatHistory(shopChat)
	require.Len(t, history, 10)
	var out [][]byte
	for _, rows := range [][]Message{history, history[:len(history)-1]} {
		params := b.buildMessageParams(b.buildContextMessages(rows), false, "customer", "Cus", "Tomer", false, "en", 0)
		raw, err := json.Marshal(params)
		require.NoError(t, err)
		var indented bytes.Buffer
		require.NoError(t, json.Indent(&indented, raw, "", "  "))
		out = append(out, indented.Bytes())
	}
	return out
}

// TestRequest_TodaysRowsAreByteIdentical: a request built from the rows a
// conversation holds today is byte for byte the one d02cfaa built (Task 4:
// rows with no image labels and no media notes render as they did, the
// cache breakpoint where it was). The goldens are what this test's builder
// printed at d02cfaa, unedited: never regenerate them from a later build.
func TestRequest_TodaysRowsAreByteIdentical(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	got := todaysRequests(t)
	require.Len(t, got, 2)
	require.Equal(t, requestGoldenAll, string(got[0]), "the whole conversation, its last block an image")
	require.Equal(t, requestGoldenText, string(got[1]), "the conversation but its last row, its last block text")
}

const requestGoldenAll = `{
  "max_tokens": 1000,
  "messages": [
    {
      "content": [
        {
          "text": "hello there",
          "type": "text"
        }
      ],
      "role": "user"
    },
    {
      "content": [
        {
          "source": {
            "file_id": "file_solo",
            "type": "file"
          },
          "type": "image"
        }
      ],
      "role": "user"
    },
    {
      "content": [
        {
          "text": "a reply",
          "type": "text"
        }
      ],
      "role": "assistant"
    },
    {
      "content": [
        {
          "text": "owner says hi",
          "type": "text"
        }
      ],
      "role": "assistant"
    },
    {
      "content": [
        {
          "text": "Image 1:",
          "type": "text"
        },
        {
          "source": {
            "file_id": "file_a",
            "type": "file"
          },
          "type": "image"
        },
        {
          "text": "Image 2:",
          "type": "text"
        },
        {
          "source": {
            "file_id": "file_b",
            "type": "file"
          },
          "type": "image"
        },
        {
          "text": "Image 3:",
          "type": "text"
        },
        {
          "source": {
            "file_id": "file_c",
            "type": "file"
          },
          "type": "image"
        },
        {
          "text": "compare these",
          "type": "text"
        }
      ],
      "role": "user"
    },
    {
      "content": [
        {
          "source": {
            "file_id": "file_x",
            "type": "file"
          },
          "type": "image"
        }
      ],
      "role": "user"
    },
    {
      "content": [
        {
          "text": "peer text",
          "type": "text"
        }
      ],
      "role": "user"
    },
    {
      "content": [
        {
          "text": "I see your screenshot",
          "type": "text"
        }
      ],
      "role": "assistant"
    },
    {
      "content": [
        {
          "text": "trimmed",
          "type": "text"
        }
      ],
      "role": "user"
    },
    {
      "content": [
        {
          "text": "Image 1:",
          "type": "text"
        },
        {
          "source": {
            "file_id": "file_d",
            "type": "file"
          },
          "type": "image"
        },
        {
          "text": "Image 2:",
          "type": "text"
        },
        {
          "source": {
            "file_id": "file_e",
            "type": "file"
          },
          "cache_control": {
            "type": "ephemeral"
          },
          "type": "image"
        }
      ],
      "role": "user"
    }
  ],
  "model": "claude-haiku-4-5"
}`

const requestGoldenText = `{
  "max_tokens": 1000,
  "messages": [
    {
      "content": [
        {
          "text": "hello there",
          "type": "text"
        }
      ],
      "role": "user"
    },
    {
      "content": [
        {
          "source": {
            "file_id": "file_solo",
            "type": "file"
          },
          "type": "image"
        }
      ],
      "role": "user"
    },
    {
      "content": [
        {
          "text": "a reply",
          "type": "text"
        }
      ],
      "role": "assistant"
    },
    {
      "content": [
        {
          "text": "owner says hi",
          "type": "text"
        }
      ],
      "role": "assistant"
    },
    {
      "content": [
        {
          "text": "Image 1:",
          "type": "text"
        },
        {
          "source": {
            "file_id": "file_a",
            "type": "file"
          },
          "type": "image"
        },
        {
          "text": "Image 2:",
          "type": "text"
        },
        {
          "source": {
            "file_id": "file_b",
            "type": "file"
          },
          "type": "image"
        },
        {
          "text": "Image 3:",
          "type": "text"
        },
        {
          "source": {
            "file_id": "file_c",
            "type": "file"
          },
          "type": "image"
        },
        {
          "text": "compare these",
          "type": "text"
        }
      ],
      "role": "user"
    },
    {
      "content": [
        {
          "source": {
            "file_id": "file_x",
            "type": "file"
          },
          "type": "image"
        }
      ],
      "role": "user"
    },
    {
      "content": [
        {
          "text": "peer text",
          "type": "text"
        }
      ],
      "role": "user"
    },
    {
      "content": [
        {
          "text": "I see your screenshot",
          "type": "text"
        }
      ],
      "role": "assistant"
    },
    {
      "content": [
        {
          "text": "trimmed",
          "cache_control": {
            "type": "ephemeral"
          },
          "type": "text"
        }
      ],
      "role": "user"
    }
  ],
  "model": "claude-haiku-4-5"
}`

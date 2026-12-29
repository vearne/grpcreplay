package plugin

import (
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/vearne/grpcreplay/protocol"
)

func newMessage(uuid string, timestamp time.Duration) *protocol.Message {
	return &protocol.Message{
		Meta:    protocol.Meta{Version: 2, UUID: uuid, Timestamp: int64(timestamp)},
		Method:  "/SearchService/CurrentTime",
		Request: &protocol.MsgItem{Body: `{"requestId":"1"}`},
	}
}

func encode(t *testing.T, msg *protocol.Message) string {
	data, err := protocol.GetCodec("simple").Marshal(msg)
	assert.Nil(t, err)
	return string(data)
}

func writeFile(t *testing.T, dir, name, content string) {
	assert.Nil(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
}

func readUUIDs(t *testing.T, in *FileDirInput, count int) []string {
	uuids := make([]string, 0, count)
	for i := 0; i < count; i++ {
		select {
		case msg := <-in.msgChan:
			uuids = append(uuids, msg.Meta.UUID)
		case <-time.After(3 * time.Second):
			t.Fatalf("expect %v messages, got:%v", count, uuids)
		}
	}
	return uuids
}

func TestFileDirInputTolerance(t *testing.T) {
	dir := t.TempDir()
	// 文件以空行开头, 中间有无法解析的消息，末尾没有分隔符
	writeFile(t, dir, "capture-1.log", "\n\n"+encode(t, newMessage("a", 1))+"\n\n"+
		"broken\n\n"+"2 x 1 0\n/only/method\n\n"+encode(t, newMessage("b", 2)))
	// 无法打开的压缩文件
	writeFile(t, dir, "capture-2.log.gz", "not gzip")
	// 不完整的压缩文件
	file, err := os.Create(filepath.Join(dir, "capture-3.log.gz"))
	assert.Nil(t, err)
	gz := gzip.NewWriter(file)
	_, _ = gz.Write([]byte(encode(t, newMessage("c", 3)) + "\n\n"))
	assert.Nil(t, gz.Flush())
	assert.Nil(t, file.Close())
	writeFile(t, dir, "capture.log", encode(t, newMessage("d", 4))+"\n\n")

	in := NewFileDirInput("simple", dir, 2, 1)
	assert.ElementsMatch(t, []string{"a", "b", "c", "d"}, readUUIDs(t, in, 4))
	assert.Nil(t, in.Close())
}

func TestFileDirInputCloseWithPendingMessages(t *testing.T) {
	dir := t.TempDir()
	content := ""
	for i := 0; i < 300; i++ {
		content += encode(t, newMessage("x", time.Duration(i)*time.Millisecond)) + "\n\n"
	}
	writeFile(t, dir, "capture.log", content)

	in := NewFileDirInput("simple", dir, 100, 1)
	_, err := in.Read()
	assert.Nil(t, err)
	// 没有人读取时，定时器的回调会阻塞在 msgChan 上
	time.Sleep(200 * time.Millisecond)
	assert.Nil(t, in.Close())
	assert.Nil(t, in.Close())
	assert.Eventually(t, func() bool {
		_, err := in.Read()
		return err == io.EOF
	}, time.Second, time.Millisecond)
	// 等待剩余的定时器到期
	time.Sleep(200 * time.Millisecond)
}

func TestFileDirRoundTripWithRotation(t *testing.T) {
	dir := t.TempDir()
	out := NewFileDirOutput("simple", dir, &FileDirOutputConfig{MaxSize: 1, MaxBackups: 100, MaxAge: 1})
	msg := newMessage("x", 1)
	msg.Request.Body = ""
	const count = 3000
	for i := 0; i < count; i++ {
		// 长度不断变化，使轮转发生在不同的位置
		msg.Request.Body += "y"
		assert.Nil(t, out.Write(msg))
	}
	assert.Nil(t, out.Close())

	// 等待后台压缩完成
	assert.Eventually(t, func() bool {
		origins, _ := filepath.Glob(filepath.Join(dir, "*.log"))
		return len(origins) == 1
	}, 5*time.Second, 10*time.Millisecond)
	files, err := getFilesAndDirs(dir)
	assert.Nil(t, err)
	assert.Greater(t, len(files), 1)
	reader := NewReinforcedReader(files, protocol.GetCodec("simple"))
	total := 0
	for {
		if _, err = reader.ReadMessage(); err != nil {
			break
		}
		total++
	}
	assert.Equal(t, io.EOF, err)
	assert.Equal(t, count, total)
}

func TestIncompleteGzipIsSkipped(t *testing.T) {
	files := removeIncompleteGzip([]string{"capture-1.log", "capture-1.log.gz", "capture-2.log.gz", "capture.log"})
	assert.Equal(t, []string{"capture-1.log", "capture-2.log.gz", "capture.log"}, files)
}

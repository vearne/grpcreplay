package plugin

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"github.com/vearne/grpcreplay/buffpool"
	"github.com/vearne/grpcreplay/protocol"
	"github.com/vearne/gtimer"
	slog "github.com/vearne/simplelog"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

type FileDirInput struct {
	codec       protocol.Codec
	msgChan     chan *protocol.Message
	timer       *gtimer.SuperTimer
	path        string
	readDepth   int
	replaySpeed float64
	// smallest timestamp
	benchmarkTimestamp int64
	reader             *ReinforcedReader
	done               chan struct{}
	closeOnce          sync.Once
}

func NewFileDirInput(codec string, path string, readDepth int, speed float64) *FileDirInput {
	var in FileDirInput
	in.codec = protocol.GetCodec(codec)
	in.msgChan = make(chan *protocol.Message, 100)
	in.done = make(chan struct{})
	in.timer = gtimer.NewSuperTimer(3)
	in.path = path
	in.readDepth = readDepth
	in.replaySpeed = speed
	in.benchmarkTimestamp = 0

	in.init()
	return &in
}

func (in *FileDirInput) init() {
	// scan directory
	files, err := getFilesAndDirs(in.path)
	if err != nil {
		slog.Fatal("FileDirInput-scan directory:%v", err)
	}
	in.reader = NewReinforcedReader(files, in.codec)
	msgList := make([]*protocol.Message, 0, in.readDepth)

	slog.Debug("readDepth:%v", in.readDepth)
	for i := 0; i < in.readDepth; i++ {
		msg, err := in.reader.ReadMessage()
		if err != nil {
			if err == io.EOF {
				break
			} else {
				slog.Fatal("ReinforcedReader read:%v", err)
			}
		}
		msgList = append(msgList, msg)
		if i == 0 {
			in.benchmarkTimestamp = msg.Meta.Timestamp
		} else if msg.Meta.Timestamp < in.benchmarkTimestamp {
			in.benchmarkTimestamp = msg.Meta.Timestamp
		}
	}
	slog.Info("benchmarkTimestamp:%v, len(msgList):%v",
		in.benchmarkTimestamp, len(msgList))
	for i := 0; i < len(msgList); i++ {
		msg := msgList[i]
		in.addTaskToTimer(msg)
	}
}

func (in *FileDirInput) addTaskToTimer(msg *protocol.Message) {
	d := time.Duration(float64(msg.Meta.Timestamp-in.benchmarkTimestamp) / in.replaySpeed)
	slog.Debug("delay:%v", time.Now().Add(d))
	task := gtimer.NewDelayedItemFunc(
		time.Now().Add(d),
		msg,
		func(t time.Time, param interface{}) {
			message := param.(*protocol.Message)
			select {
			case in.msgChan <- message:
			case <-in.done:
				return
			}
			// Keep the total number of messages in the priority queue constant
			newMessage, err := in.reader.ReadMessage()
			if err != nil {
				if err == io.EOF {
					slog.Debug("All files are read")
				} else {
					slog.Error("ReinforcedReader read:%v", err)
				}
				return
			} else {
				in.addTaskToTimer(newMessage)
			}
		},
	)
	in.timer.Add(task)
}

func (in *FileDirInput) Read() (msg *protocol.Message, err error) {
	select {
	case msg = <-in.msgChan:
		return msg, nil
	case <-in.done:
		return nil, io.EOF
	}
}

// Close 停止重放，尚未到发送时间的消息会被丢弃
func (in *FileDirInput) Close() (err error) {
	in.closeOnce.Do(func() {
		// 定时器的回调可能正在写 msgChan，因此不能关闭 msgChan
		close(in.done)
		in.timer.Stop()
		err = in.reader.Close()
	})
	return err
}

type ReinforcedReader struct {
	sync.Mutex
	codec     protocol.Codec
	file      *os.File
	reader    *bufio.Reader
	filepaths []string
	index     int
	EOF       bool
}

func NewReinforcedReader(filepaths []string, codec protocol.Codec) *ReinforcedReader {
	var r ReinforcedReader
	r.index = 0
	r.codec = codec

	sort.Strings(filepaths)
	r.filepaths = filepaths

	slog.Debug("create ReinforcedReader, files:%v", filepaths)
	if len(r.filepaths) <= 0 {
		slog.Fatal("ReinforcedReader:no file to read")
	}

	var err error
	r.file, r.reader, err = createReader(r.filepaths[0])
	if err != nil {
		slog.Fatal("read file [%v]:%v", r.filepaths[0], err)
	}
	return &r
}

func createReader(path string) (file *os.File, reader *bufio.Reader, err error) {
	var gz *gzip.Reader
	// gzip file
	if strings.HasSuffix(path, ".gz") {
		file, err = os.Open(path)
		if err != nil {
			return
		}
		gz, err = gzip.NewReader(file)
		reader = bufio.NewReader(gz)
		if err != nil {
			return
		}
	} else {
		file, err = os.Open(path)
		if err != nil {
			return
		}
		return file, bufio.NewReader(file), nil
	}
	return
}

func (r *ReinforcedReader) Close() error {
	r.Lock()
	defer r.Unlock()

	if r.EOF {
		return nil
	}
	r.EOF = true
	return r.file.Close()
}

// NextFile 切换到下一个可以打开的文件，没有更多文件时返回 io.EOF
func (r *ReinforcedReader) NextFile() error {
	// close old file
	if err := r.file.Close(); err != nil {
		slog.Warn("close file [%v]:%v", r.filepaths[r.index], err)
	}
	for r.index+1 < len(r.filepaths) {
		r.index++
		path := r.filepaths[r.index]
		file, reader, err := createReader(path)
		if err != nil {
			slog.Error("skip file [%v]:%v", path, err)
			if file != nil {
				file.Close()
			}
			continue
		}
		slog.Info("switch to file:%v", path)
		r.file, r.reader = file, reader
		return nil
	}
	r.EOF = true
	slog.Info("All files are read")
	return io.EOF
}

// ReadMessage 读取下一条消息，无法解析的消息会被跳过。全部读完后返回 io.EOF
func (r *ReinforcedReader) ReadMessage() (*protocol.Message, error) {
	r.Lock()
	defer r.Unlock()

	bf := buffpool.GetBuff()
	defer buffpool.PutBuff(bf)

	for !r.EOF {
		bf.Reset()
		err := r.readBlock(bf)
		if bf.Len() > 0 {
			var msg protocol.Message
			decodeErr := r.codec.Unmarshal(bytes.TrimRight(bf.Bytes(), "\n"), &msg)
			if decodeErr == nil {
				return &msg, nil
			}
			slog.Error("skip invalid message, file:%v, error:%v", r.filepaths[r.index], decodeErr)
		}
		if err == nil {
			continue
		}
		if err != io.EOF {
			slog.Error("read file [%v]:%v", r.filepaths[r.index], err)
		}
		if err = r.NextFile(); err != nil {
			return nil, err
		}
	}
	return nil, io.EOF
}

// readBlock 读取以空行结尾的一段内容，忽略开头的空行。
// 文件末尾的内容可以没有空行，此时下一次调用会返回 io.EOF
func (r *ReinforcedReader) readBlock(bf *bytes.Buffer) error {
	for {
		// line contains delimiter
		line, err := r.reader.ReadBytes('\n')
		isBlank := len(bytes.TrimRight(line, "\r\n")) <= 0
		if !isBlank {
			bf.Write(line)
		}
		if err != nil {
			if err == io.EOF && bf.Len() > 0 {
				return nil
			}
			return err
		}
		if isBlank && bf.Len() > 0 {
			return nil
		}
	}
}

/*
-rw-r--r--  1 root  wheel   299464 10 14 13:50 capture-2022-10-14T05-50-39.473.log.gz
-rw-r--r--  1 root  wheel   299153 10 14 13:50 capture-2022-10-14T05-50-41.733.log.gz
-rw-r--r--  1 root  wheel   300325 10 14 13:50 capture-2022-10-14T05-50-44.328.log.gz
-rw-r--r--  1 root  wheel  7333254 10 14 13:50 capture.log
*/
func getFilesAndDirs(dirPth string) (files []string, err error) {
	fileInfoList, err := os.ReadDir(dirPth)
	if err != nil {
		return nil, err
	}

	PthSep := string(os.PathSeparator)
	files = make([]string, 0)
	for _, fi := range fileInfoList {
		if fi.IsDir() { // 目录, 递归遍历
			continue
		}
		name := fi.Name()
		if !strings.HasPrefix(name, "capture") {
			continue
		}

		if strings.HasSuffix(name, ".log") || strings.HasSuffix(name, ".log.gz") {
			files = append(files, dirPth+PthSep+fi.Name())
		}
	}
	return removeIncompleteGzip(files), nil
}

// removeIncompleteGzip 原文件在压缩完成后才会被删除。
// 如果两者同时存在，说明压缩没有完成，只保留原文件，避免重复读取。
func removeIncompleteGzip(files []string) []string {
	exist := make(map[string]struct{}, len(files))
	for _, file := range files {
		exist[file] = struct{}{}
	}
	result := make([]string, 0, len(files))
	for _, file := range files {
		if origin, isGzip := strings.CutSuffix(file, ".gz"); isGzip {
			if _, ok := exist[origin]; ok {
				slog.Warn("skip incomplete file:%v", file)
				continue
			}
		}
		result = append(result, file)
	}
	return result
}

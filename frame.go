package main

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// pbbp2 帧编解码：飞书长连接的线格式（protobuf）。
//
//	type Frame {
//	  uint64 SeqID = 1; uint64 LogID = 2; int32 service = 3; int32 method = 4;
//	  repeated Header headers = 5; string payloadEncoding = 6;
//	  string payloadType = 7; bytes payload = 8; string LogIDNew = 9;
//	}
//	type Header { string key = 1; string value = 2; }
//
// 字段号来自官方 SDK 内嵌的 pbbp2 定义，这里手写编解码，避免引入 protobuf 依赖。

const (
	frameMethodControl int32 = 0
	frameMethodData    int32 = 1
)

type frameHeader struct {
	Key   string
	Value string
}

type frame struct {
	SeqID           uint64
	LogID           uint64
	Service         int32
	Method          int32
	Headers         []frameHeader
	PayloadEncoding string
	PayloadType     string
	Payload         []byte
	LogIDNew        string
}

func (f *frame) header(key string) string {
	for _, h := range f.Headers {
		if h.Key == key {
			return h.Value
		}
	}
	return ""
}

func appendVarint(b []byte, v uint64) []byte {
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(tmp[:], v)
	return append(b, tmp[:n]...)
}

func appendTag(b []byte, fieldNum, wireType int) []byte {
	return appendVarint(b, uint64(fieldNum<<3|wireType))
}

func appendBytesField(b []byte, fieldNum int, data []byte) []byte {
	b = appendTag(b, fieldNum, 2)
	b = appendVarint(b, uint64(len(data)))
	return append(b, data...)
}

func appendStringField(b []byte, fieldNum int, s string) []byte {
	return appendBytesField(b, fieldNum, []byte(s))
}

func encodeFrame(f *frame) []byte {
	b := make([]byte, 0, 64+len(f.Payload))
	b = appendTag(b, 1, 0)
	b = appendVarint(b, f.SeqID)
	b = appendTag(b, 2, 0)
	b = appendVarint(b, f.LogID)
	b = appendTag(b, 3, 0)
	b = appendVarint(b, uint64(int64(f.Service)))
	b = appendTag(b, 4, 0)
	b = appendVarint(b, uint64(int64(f.Method)))
	for _, h := range f.Headers {
		hb := appendStringField(nil, 1, h.Key)
		hb = appendStringField(hb, 2, h.Value)
		b = appendBytesField(b, 5, hb)
	}
	if f.PayloadEncoding != "" {
		b = appendStringField(b, 6, f.PayloadEncoding)
	}
	if f.PayloadType != "" {
		b = appendStringField(b, 7, f.PayloadType)
	}
	if f.Payload != nil {
		b = appendBytesField(b, 8, f.Payload)
	}
	if f.LogIDNew != "" {
		b = appendStringField(b, 9, f.LogIDNew)
	}
	return b
}

var errTruncated = errors.New("protobuf 数据被截断")

type frameReader struct {
	b   []byte
	pos int
}

func (r *frameReader) varint() (uint64, error) {
	v, n := binary.Uvarint(r.b[r.pos:])
	if n <= 0 {
		return 0, errTruncated
	}
	r.pos += n
	return v, nil
}

func (r *frameReader) bytes() ([]byte, error) {
	n, err := r.varint()
	if err != nil {
		return nil, err
	}
	if uint64(len(r.b)-r.pos) < n {
		return nil, errTruncated
	}
	out := r.b[r.pos : r.pos+int(n)]
	r.pos += int(n)
	return out, nil
}

func (r *frameReader) skip(wireType int) error {
	switch wireType {
	case 0:
		_, err := r.varint()
		return err
	case 1:
		if len(r.b)-r.pos < 8 {
			return errTruncated
		}
		r.pos += 8
		return nil
	case 2:
		_, err := r.bytes()
		return err
	case 5:
		if len(r.b)-r.pos < 4 {
			return errTruncated
		}
		r.pos += 4
		return nil
	default:
		return fmt.Errorf("未知 wire type %d", wireType)
	}
}

func decodeFrame(data []byte) (*frame, error) {
	r := &frameReader{b: data}
	f := &frame{}
	var seen [10]bool
	for r.pos < len(r.b) {
		tag, err := r.varint()
		if err != nil {
			return nil, err
		}
		fieldNum := int(tag >> 3)
		wireType := int(tag & 7)
		if fieldNum >= 1 && fieldNum <= 9 {
			seen[fieldNum] = true
		}
		switch fieldNum {
		case 1, 2, 3, 4:
			v, err := r.varint()
			if err != nil {
				return nil, err
			}
			switch fieldNum {
			case 1:
				f.SeqID = v
			case 2:
				f.LogID = v
			case 3:
				f.Service = int32(int64(v))
			case 4:
				f.Method = int32(int64(v))
			}
		case 5:
			hb, err := r.bytes()
			if err != nil {
				return nil, err
			}
			h, err := decodeHeader(hb)
			if err != nil {
				return nil, err
			}
			f.Headers = append(f.Headers, h)
		case 6, 7, 9:
			s, err := r.bytes()
			if err != nil {
				return nil, err
			}
			switch fieldNum {
			case 6:
				f.PayloadEncoding = string(s)
			case 7:
				f.PayloadType = string(s)
			case 9:
				f.LogIDNew = string(s)
			}
		case 8:
			p, err := r.bytes()
			if err != nil {
				return nil, err
			}
			f.Payload = append([]byte(nil), p...)
		default:
			if err := r.skip(wireType); err != nil {
				return nil, err
			}
		}
	}
	for _, num := range []int{1, 2, 3, 4} {
		if !seen[num] {
			return nil, fmt.Errorf("帧缺少必填字段 %d", num)
		}
	}
	return f, nil
}

func decodeHeader(data []byte) (frameHeader, error) {
	r := &frameReader{b: data}
	var h frameHeader
	for r.pos < len(r.b) {
		tag, err := r.varint()
		if err != nil {
			return h, err
		}
		switch int(tag >> 3) {
		case 1, 2:
			s, err := r.bytes()
			if err != nil {
				return h, err
			}
			if int(tag>>3) == 1 {
				h.Key = string(s)
			} else {
				h.Value = string(s)
			}
		default:
			if err := r.skip(int(tag & 7)); err != nil {
				return h, err
			}
		}
	}
	return h, nil
}

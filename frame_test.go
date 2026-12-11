package main

import (
	"bytes"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	want := &frame{
		SeqID:           42,
		LogID:           7,
		Service:         1234,
		Method:          frameMethodData,
		Headers:         []frameHeader{{Key: "type", Value: "event"}, {Key: "message_id", Value: "m1"}},
		PayloadEncoding: "json",
		Payload:         []byte(`{"hello":"世界"}`),
	}
	got, err := decodeFrame(encodeFrame(want))
	if err != nil {
		t.Fatal(err)
	}
	if got.SeqID != want.SeqID || got.LogID != want.LogID || got.Service != want.Service || got.Method != want.Method {
		t.Errorf("标量字段不一致: got %+v", got)
	}
	if len(got.Headers) != 2 || got.Headers[0] != want.Headers[0] || got.Headers[1] != want.Headers[1] {
		t.Errorf("headers 不一致: %+v", got.Headers)
	}
	if got.PayloadEncoding != want.PayloadEncoding || !bytes.Equal(got.Payload, want.Payload) {
		t.Errorf("payload 不一致: %q %q", got.PayloadEncoding, got.Payload)
	}
	if got.header("type") != "event" || got.header("missing") != "" {
		t.Errorf("header() 查找异常")
	}
}

func TestPingFrameGoldenBytes(t *testing.T) {
	ping := &frame{
		Service: 42,
		Method:  frameMethodControl,
		Headers: []frameHeader{{Key: "type", Value: "ping"}},
	}
	want := []byte{
		0x08, 0x00, // SeqID=0
		0x10, 0x00, // LogID=0
		0x18, 0x2a, // service=42
		0x20, 0x00, // method=0
		0x2a, 0x0c, // headers, len 12
		0x0a, 0x04, 't', 'y', 'p', 'e',
		0x12, 0x04, 'p', 'i', 'n', 'g',
	}
	if got := encodeFrame(ping); !bytes.Equal(got, want) {
		t.Fatalf("ping 帧字节不一致:\n got %x\nwant %x", got, want)
	}
}

func TestDecodeFrameErrors(t *testing.T) {
	if _, err := decodeFrame([]byte{0x08, 0x01}); err == nil {
		t.Error("缺少必填字段应报错")
	}
	if _, err := decodeFrame([]byte{0x08}); err == nil {
		t.Error("截断应报错")
	}
	// 未知字段应被跳过：field1=1, field15(varint)=7, field2=2, field3=3, field4=4
	data := []byte{0x08, 0x01, 0x78, 0x07, 0x10, 0x02, 0x18, 0x03, 0x20, 0x04}
	f, err := decodeFrame(data)
	if err != nil {
		t.Fatal(err)
	}
	if f.SeqID != 1 || f.LogID != 2 || f.Service != 3 || f.Method != 4 {
		t.Errorf("未知字段跳过后字段错误: %+v", f)
	}
}

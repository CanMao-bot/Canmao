package adapter

import (
	"encoding/base64"
	"strings"
	"testing"
)

// 1x1 PNG / JPEG, 用来锁住“图片通道只接受 png/jpg”的本地闸。
const (
	tinyPNG  = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="
	tinyJPEG = "/9j/4AAQSkZJRgABAQEAYABgAAD/2wBDAAgGBgcGBQgHBwcJCQgKDBQNDAsLDBkSEw8UHRofHh0aHBwgJC4nICIsIxwcKDcpLDAxNDQ0Hyc5PTgyPC4zNDL/wAALCAABAAEBAREA/8QAFAABAAAAAAAAAAAAAAAAAAAACf/EABQQAQAAAAAAAAAAAAAAAAAAAAD/2gAIAQEAAD8AKp//2Q=="
)

func TestValidateImageDataAcceptsPNGAndJPEG(t *testing.T) {
	for name, encoded := range map[string]string{"png": tinyPNG, "jpg": tinyJPEG} {
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatalf("%s 测试数据不是合法 base64: %v", name, err)
		}
		if err := validateImageData(data); err != nil {
			t.Fatalf("%s 应被接受: %v", name, err)
		}
		if got := imageFormat(data); got != name {
			t.Fatalf("魔数识别 = %q, want %q", got, name)
		}
	}
}

func TestValidateImageDataRejectsUnsupportedFormat(t *testing.T) {
	for _, data := range [][]byte{
		[]byte("GIF89a\x01\x00\x01\x00"),
		[]byte("RIFF....WEBP"),
		{},
	} {
		err := validateImageData(data)
		if err == nil || !strings.Contains(err.Error(), "仅支持 JPG/PNG") {
			t.Fatalf("不支持的图片格式应明确报错, got %v", err)
		}
	}
}

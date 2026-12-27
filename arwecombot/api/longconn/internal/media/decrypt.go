package media

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"io"
)

const paddingUnit = 32

var errCiphertext = errors.New("media: invalid encrypted file")

func decodeKey(encoded string) ([]byte, error) {
	var key []byte
	var err error
	switch len(encoded) {
	case 43:
		key, err = base64.RawStdEncoding.Strict().DecodeString(encoded)
	case 44:
		key, err = base64.StdEncoding.Strict().DecodeString(encoded)
	default:
		return nil, ErrInvalid
	}
	if err != nil || len(key) != 32 {
		return nil, ErrInvalid
	}
	return key, nil
}

// readChunk 保留底层读错误，包括与最后一段数据同时返回的错误。
// io.ReadFull 会把正常短尾转成 ErrUnexpectedEOF，也可能在填满缓冲时吞掉读错误。
func readChunk(ctx context.Context, src io.Reader, buf []byte) (int, error) {
	n := 0
	for n < len(buf) {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		count, err := src.Read(buf[n:])
		n += count
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// 企业微信的 PKCS#7 填充单位为 32 字节，与 AES 分组大小不同。
// 保留最后一个填充单位，直至确认 EOF，恰好整块结束时也要校验填充。
func decrypt(ctx context.Context, dst io.Writer, src io.Reader, key []byte) error {
	block, err := aes.NewCipher(key)
	if err != nil {
		return ErrInvalid
	}
	mode := cipher.NewCBCDecrypter(block, key[:aes.BlockSize])
	buf := make([]byte, 32*1024)
	var tail []byte
	for {
		n, readErr := readChunk(ctx, src, buf)
		if readErr != nil && readErr != io.EOF {
			return readErr
		}
		if n%paddingUnit != 0 {
			return errCiphertext
		}
		if n > 0 {
			mode.CryptBlocks(buf[:n], buf[:n])
			if len(tail) > 0 {
				if err = writeAll(dst, tail); err != nil {
					return err
				}
			}
			if err = writeAll(dst, buf[:n-paddingUnit]); err != nil {
				return err
			}
			tail = append(tail[:0], buf[n-paddingUnit:n]...)
		}
		if readErr != nil {
			break
		}
	}
	if len(tail) == 0 {
		return errCiphertext
	}
	n := int(tail[paddingUnit-1])
	if n == 0 || n > paddingUnit || !bytes.Equal(tail[paddingUnit-n:], bytes.Repeat([]byte{byte(n)}, n)) {
		return errCiphertext
	}
	return writeAll(dst, tail[:paddingUnit-n])
}

func writeAll(dst io.Writer, p []byte) error {
	if len(p) == 0 {
		return nil
	}
	n, err := dst.Write(p)
	if err == nil && n != len(p) {
		return io.ErrShortWrite
	}
	return err
}

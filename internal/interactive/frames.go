package interactive

import (
	"encoding/binary"
	"encoding/json"
	"io"
)

type frame struct {
	Type    string `json:"type"`
	Token   string `json:"token,omitempty"`
	Data    []byte `json:"data,omitempty"`
	Columns uint32 `json:"columns,omitempty"`
	Rows    uint32 `json:"rows,omitempty"`
	Message string `json:"message,omitempty"`
}

func readFrame(reader io.Reader) (frame, error) {
	var size [4]byte
	if _, err := io.ReadFull(reader, size[:]); err != nil {
		return frame{}, err
	}
	length := binary.BigEndian.Uint32(size[:])
	if length == 0 || length > MaxFrameBytes {
		return frame{}, ErrInvalid
	}
	data := make([]byte, length)
	if _, err := io.ReadFull(reader, data); err != nil {
		return frame{}, err
	}
	var message frame
	if err := json.Unmarshal(data, &message); err != nil {
		return frame{}, err
	}
	return message, nil
}

func writeFrame(writer io.Writer, message frame) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	if len(data) > MaxFrameBytes {
		return ErrInvalid
	}
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(data)))
	if _, err := writer.Write(size[:]); err != nil {
		return err
	}
	_, err = writer.Write(data)
	return err
}

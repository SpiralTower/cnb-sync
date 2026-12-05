package backup

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"strconv"
	"time"
)

type streamTarWriter struct {
	output io.Writer
	writer *tar.Writer
}

func newStreamTarWriter(output io.Writer) *streamTarWriter {
	return &streamTarWriter{
		output: output,
		writer: tar.NewWriter(output),
	}
}

func (writer *streamTarWriter) WriteHeader(header *tar.Header) error {
	return writer.writer.WriteHeader(header)
}

func (writer *streamTarWriter) Write(data []byte) (int, error) {
	if writer.writer == nil {
		return 0, fmt.Errorf("write tar data before header")
	}
	return writer.writer.Write(data)
}

func (writer *streamTarWriter) flush() error {
	if writer.writer == nil {
		return nil
	}
	return writer.writer.Flush()
}

func (writer *streamTarWriter) Close() error {
	if err := writer.flush(); err != nil {
		return err
	}
	writer.writer = nil
	_, err := writer.output.Write(make([]byte, 2*tarBlockSize))
	return err
}

func (writer *streamTarWriter) writeSparseEntry(header *tar.Header, records map[string]string, extents []sparseExtent, file io.ReaderAt) error {
	return writer.writeSparseEntryWithMap(header, records, extents, file, formatSparseMap(extents))
}

func (writer *streamTarWriter) writeSparseEntryWithMap(header *tar.Header, records map[string]string, extents []sparseExtent, file io.ReaderAt, sparseMap []byte) error {
	if err := writer.flush(); err != nil {
		return err
	}
	paxRecords := make(map[string]string, len(records)+1)
	for key, value := range records {
		paxRecords[key] = value
	}
	paxRecords["size"] = strconv.FormatInt(header.Size, 10)
	paxHeader, err := encodeLocalPAXHeader(paxRecords)
	if err != nil {
		return err
	}
	mainHeader := *header
	mainHeader.Uid = 0
	mainHeader.Gid = 0
	mainHeader.Uname = ""
	mainHeader.Gname = ""
	mainHeader.ModTime = time.Time{}
	mainHeader.AccessTime = time.Time{}
	mainHeader.ChangeTime = time.Time{}
	mainHeader.PAXRecords = nil
	mainHeader.Size = 0
	mainHeader.Format = tar.FormatUSTAR
	mainData, err := encodeMainHeader(&mainHeader)
	if err != nil {
		return err
	}
	if _, err := writer.output.Write(paxHeader); err != nil {
		return err
	}
	if _, err := writer.output.Write(mainData); err != nil {
		return err
	}
	if len(sparseMap) > 0 {
		if _, err := writer.output.Write(sparseMap); err != nil {
			return err
		}
	}
	for _, extent := range extents {
		section := io.NewSectionReader(file, extent.offset, extent.length)
		if _, err := io.CopyN(writer.output, section, extent.length); err != nil {
			return err
		}
	}
	padding := (tarBlockSize - int(header.Size%tarBlockSize)) % tarBlockSize
	if padding > 0 {
		if _, err := writer.output.Write(make([]byte, padding)); err != nil {
			return err
		}
	}
	writer.writer = tar.NewWriter(writer.output)
	return nil
}

func encodeLocalPAXHeader(records map[string]string) ([]byte, error) {
	header := &tar.Header{
		Name:       "PaxHeaders.0/sparse",
		Typeflag:   tar.TypeXGlobalHeader,
		PAXRecords: records,
		Format:     tar.FormatPAX,
	}
	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	if err := writer.WriteHeader(header); err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	data := bytes.Clone(buffer.Bytes())
	if len(data) < tarBlockSize || data[156] != tar.TypeXGlobalHeader {
		return nil, fmt.Errorf("encode sparse PAX header: unexpected tar output")
	}
	data[156] = tar.TypeXHeader
	setTarChecksum(data[:tarBlockSize])
	return data, nil
}

func encodeMainHeader(header *tar.Header) ([]byte, error) {
	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	if err := writer.WriteHeader(header); err != nil {
		return nil, err
	}
	if buffer.Len() != tarBlockSize {
		return nil, fmt.Errorf("encode sparse tar header: got %d bytes, want %d", buffer.Len(), tarBlockSize)
	}
	return bytes.Clone(buffer.Bytes()), nil
}

func setTarChecksum(block []byte) {
	for index := 148; index < 156; index++ {
		block[index] = ' '
	}
	var sum int64
	for _, value := range block {
		sum += int64(value)
	}
	copy(block[148:156], fmt.Sprintf("%06o\x00 ", sum))
}

func paxTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return strconv.FormatInt(value.Unix(), 10) + "." + fmt.Sprintf("%09d", value.Nanosecond())
}

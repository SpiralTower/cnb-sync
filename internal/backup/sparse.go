package backup

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const tarBlockSize = 512

type sparseExtent struct {
	offset int64
	length int64
}

type recordingReader struct {
	reader io.Reader
	data   []byte
	active bool
}

func (r *recordingReader) Read(buffer []byte) (int, error) {
	n, err := r.reader.Read(buffer)
	if r.active && n > 0 {
		r.data = append(r.data, buffer[:n]...)
	}
	return n, err
}

func (r *recordingReader) begin() {
	r.data = r.data[:0]
	r.active = true
}

func (r *recordingReader) end() []byte {
	r.active = false
	return bytes.Clone(r.data)
}

func fileDataExtents(file *os.File, size int64) ([]sparseExtent, bool, error) {
	if size == 0 {
		return nil, false, nil
	}
	fd := int(file.Fd())
	position := int64(0)
	var extents []sparseExtent
	sparse := false
	for position < size {
		dataOffset, err := unix.Seek(fd, position, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) {
			sparse = true
			break
		}
		if sparseUnsupported(err) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("seek data at %d: %w", position, err)
		}
		if dataOffset < position || dataOffset >= size {
			sparse = true
			break
		}
		if dataOffset > position {
			sparse = true
		}
		holeOffset, err := unix.Seek(fd, dataOffset, unix.SEEK_HOLE)
		if errors.Is(err, unix.ENXIO) {
			holeOffset = size
		} else if sparseUnsupported(err) {
			return nil, false, nil
		} else if err != nil {
			return nil, false, fmt.Errorf("seek hole at %d: %w", dataOffset, err)
		}
		if holeOffset <= dataOffset {
			return nil, false, errors.New("filesystem returned a non-positive data extent")
		}
		if holeOffset > size {
			holeOffset = size
		}
		extents = append(extents, sparseExtent{offset: dataOffset, length: holeOffset - dataOffset})
		position = holeOffset
	}
	return extents, sparse, nil
}

func sparseUnsupported(err error) bool {
	return errors.Is(err, unix.EINVAL) ||
		errors.Is(err, unix.ENOTSUP) ||
		errors.Is(err, unix.EOPNOTSUPP)
}

func formatSparseMap(extents []sparseExtent) []byte {
	var builder strings.Builder
	builder.WriteString(strconv.Itoa(len(extents)))
	builder.WriteByte('\n')
	for _, extent := range extents {
		builder.WriteString(strconv.FormatInt(extent.offset, 10))
		builder.WriteByte('\n')
		builder.WriteString(strconv.FormatInt(extent.length, 10))
		builder.WriteByte('\n')
	}
	data := []byte(builder.String())
	padding := (tarBlockSize - len(data)%tarBlockSize) % tarBlockSize
	return append(data, make([]byte, padding)...)
}

func sparsePhysicalSize(extents []sparseExtent) int64 {
	total := int64(len(formatSparseMap(extents)))
	for _, extent := range extents {
		total += extent.length
	}
	return total
}

func sparseHeaderName(_ string) string {
	return "GNUSparseFile.0"
}

func sparseExtents(header *tar.Header, captured []byte) ([]sparseExtent, bool, error) {
	if header.Typeflag == tar.TypeGNUSparse {
		extents, err := oldGNUSparseExtents(captured)
		return extents, true, err
	}
	if !hasGNUSparseRecords(header) {
		return nil, false, nil
	}
	if sizeText := header.PAXRecords["GNU.sparse.size"]; sizeText != "" {
		size, err := strconv.ParseInt(sizeText, 10, 64)
		if err != nil || size < 0 {
			return nil, true, errors.New("invalid GNU sparse logical size")
		}
		header.Size = size
	} else if sizeText := header.PAXRecords["GNU.sparse.realsize"]; sizeText != "" {
		size, err := strconv.ParseInt(sizeText, 10, 64)
		if err != nil || size < 0 {
			return nil, true, errors.New("invalid GNU sparse logical size")
		}
		header.Size = size
	}
	major, minor := header.PAXRecords["GNU.sparse.major"], header.PAXRecords["GNU.sparse.minor"]
	switch {
	case major == "1" && minor == "0":
		extents, err := paxSparseExtents10(captured)
		return extents, true, err
	case major == "0" && (minor == "0" || minor == "1"):
		extents, err := parseSparseMap01(header.PAXRecords)
		return extents, true, err
	case major != "" || minor != "":
		return nil, true, fmt.Errorf("unsupported GNU sparse PAX version %s.%s", major, minor)
	case header.PAXRecords["GNU.sparse.numblocks"] != "" || header.PAXRecords["GNU.sparse.map"] != "":
		extents, err := parseSparseMap01(header.PAXRecords)
		return extents, true, err
	default:
		return nil, true, errors.New("GNU sparse PAX records have no map")
	}
}

func hasGNUSparseRecords(header *tar.Header) bool {
	for key := range header.PAXRecords {
		if strings.HasPrefix(key, "GNU.sparse.") {
			return true
		}
	}
	return false
}

func parseSparseMap01(records map[string]string) ([]sparseExtent, error) {
	count, err := strconv.ParseInt(records["GNU.sparse.numblocks"], 10, 64)
	if err != nil || count < 0 {
		return nil, errors.New("invalid GNU sparse block count")
	}
	values := strings.Split(records["GNU.sparse.map"], ",")
	if count == 0 && len(values) == 1 && values[0] == "" {
		return nil, nil
	}
	if int64(len(values)) != count*2 {
		return nil, errors.New("GNU sparse map length does not match block count")
	}
	extents := make([]sparseExtent, 0, count)
	for index := 0; index < len(values); index += 2 {
		offset, offsetErr := strconv.ParseInt(values[index], 10, 64)
		length, lengthErr := strconv.ParseInt(values[index+1], 10, 64)
		if offsetErr != nil || lengthErr != nil {
			return nil, errors.New("invalid GNU sparse map number")
		}
		extents = append(extents, sparseExtent{offset: offset, length: length})
	}
	return extents, nil
}

func paxSparseExtents10(captured []byte) ([]sparseExtent, error) {
	_, dataOffset, err := findTarEntry(captured)
	if err != nil {
		return nil, err
	}
	return parseSparseMap10(captured[dataOffset:])
}

func parseSparseMap10(data []byte) ([]sparseExtent, error) {
	readNumber := func() (int64, error) {
		index := bytes.IndexByte(data, '\n')
		if index < 0 {
			return 0, io.ErrUnexpectedEOF
		}
		value, err := strconv.ParseInt(string(data[:index]), 10, 64)
		data = data[index+1:]
		return value, err
	}
	count, err := readNumber()
	if err != nil || count < 0 || count > 1<<20 {
		return nil, errors.New("invalid GNU sparse 1.0 block count")
	}
	extents := make([]sparseExtent, 0, count)
	for range count {
		offset, offsetErr := readNumber()
		length, lengthErr := readNumber()
		if offsetErr != nil || lengthErr != nil {
			return nil, errors.New("invalid GNU sparse 1.0 map")
		}
		extents = append(extents, sparseExtent{offset: offset, length: length})
	}
	return extents, nil
}

func oldGNUSparseExtents(captured []byte) ([]sparseExtent, error) {
	blockOffset, dataOffset, err := findTarEntry(captured)
	if err != nil {
		return nil, err
	}
	block := captured[blockOffset : blockOffset+tarBlockSize]
	var extents []sparseExtent
	appendEntries := func(raw []byte, count int) error {
		for index := 0; index < count; index++ {
			entry := raw[index*24 : (index+1)*24]
			if entry[0] == 0 {
				continue
			}
			offset, offsetErr := parseTarNumber(entry[:12])
			length, lengthErr := parseTarNumber(entry[12:24])
			if offsetErr != nil || lengthErr != nil {
				return errors.New("invalid old GNU sparse map")
			}
			extents = append(extents, sparseExtent{offset: offset, length: length})
		}
		return nil
	}
	if err := appendEntries(block[386:386+24*4], 4); err != nil {
		return nil, err
	}
	extended := block[482] != 0
	for extended {
		if dataOffset+tarBlockSize > len(captured) {
			return nil, io.ErrUnexpectedEOF
		}
		extension := captured[dataOffset : dataOffset+tarBlockSize]
		if err := appendEntries(extension[:24*21], 21); err != nil {
			return nil, err
		}
		extended = extension[24*21] != 0
		dataOffset += tarBlockSize
	}
	return extents, nil
}

func findTarEntry(captured []byte) (blockOffset int, dataOffset int, err error) {
	blockOffset, err = findFirstTarHeader(captured)
	if err != nil {
		return 0, 0, err
	}
	for blockOffset+tarBlockSize <= len(captured) {
		block := captured[blockOffset : blockOffset+tarBlockSize]
		if allZero(block) {
			blockOffset += tarBlockSize
			continue
		}
		if !validTarHeaderChecksum(block) {
			return 0, 0, errors.New("invalid captured tar header")
		}
		size, sizeErr := parseTarNumber(block[124:136])
		if sizeErr != nil || size < 0 {
			return 0, 0, errors.New("invalid captured tar header size")
		}
		typeflag := block[156]
		dataOffset = blockOffset + tarBlockSize
		switch typeflag {
		case tar.TypeXHeader, tar.TypeXGlobalHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
			blockOffset = dataOffset + int((size+tarBlockSize-1)/tarBlockSize)*tarBlockSize
			continue
		default:
			return blockOffset, dataOffset, nil
		}
	}
	return 0, 0, errors.New("captured tar entry header was not found")
}

func findFirstTarHeader(captured []byte) (int, error) {
	for offset := 0; offset < tarBlockSize && offset+tarBlockSize <= len(captured); offset++ {
		if validTarHeaderChecksum(captured[offset : offset+tarBlockSize]) {
			return offset, nil
		}
	}
	return 0, errors.New("captured tar entry header was not found")
}

func validTarHeaderChecksum(block []byte) bool {
	if len(block) != tarBlockSize {
		return false
	}
	want, err := parseTarNumber(block[148:156])
	if err != nil {
		return false
	}
	var unsigned, signed int64
	for index, value := range block {
		if index >= 148 && index < 156 {
			value = ' '
		}
		unsigned += int64(value)
		signed += int64(int8(value))
	}
	return want == unsigned || want == signed
}

func parseTarNumber(field []byte) (int64, error) {
	if len(field) > 0 && field[0]&0x80 != 0 {
		var inverse byte
		if field[0]&0x40 != 0 {
			inverse = 0xff
		}
		var value uint64
		for index, current := range field {
			current ^= inverse
			if index == 0 {
				current &= 0x7f
			}
			if value>>56 != 0 {
				return 0, errors.New("tar numeric field overflows")
			}
			value = value<<8 | uint64(current)
		}
		if value>>63 != 0 {
			return 0, errors.New("tar numeric field overflows")
		}
		if inverse == 0xff {
			return ^int64(value), nil
		}
		return int64(value), nil
	}
	value := strings.Trim(string(field), " \x00")
	if value == "" {
		return 0, nil
	}
	return strconv.ParseInt(value, 8, 64)
}

func validateSparseExtents(extents []sparseExtent, logicalSize int64) error {
	if logicalSize < 0 {
		return errors.New("sparse file has a negative logical size")
	}
	previousEnd := int64(0)
	for _, extent := range extents {
		if extent.offset < previousEnd || extent.length < 0 || extent.offset > logicalSize ||
			extent.length > logicalSize-extent.offset {
			return errors.New("sparse extents overlap or exceed the logical file size")
		}
		previousEnd = extent.offset + extent.length
	}
	return nil
}

func allZero(data []byte) bool {
	for _, value := range data {
		if value != 0 {
			return false
		}
	}
	return true
}

func extractSparseFile(file *os.File, reader io.Reader, logicalSize int64, extents []sparseExtent) error {
	if err := validateSparseExtents(extents, logicalSize); err != nil {
		return err
	}
	if len(extents) == 0 {
		return file.Truncate(logicalSize)
	}
	position := int64(0)
	for _, extent := range extents {
		if extent.offset > position {
			if _, err := io.CopyN(io.Discard, reader, extent.offset-position); err != nil {
				return err
			}
		}
		if _, err := file.Seek(extent.offset, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.CopyN(file, reader, extent.length); err != nil {
			return err
		}
		position = extent.offset + extent.length
	}
	if position < logicalSize {
		if _, err := io.CopyN(io.Discard, reader, logicalSize-position); err != nil {
			return err
		}
	}
	return file.Truncate(logicalSize)
}

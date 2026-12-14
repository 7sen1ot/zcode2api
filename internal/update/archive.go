package update

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"strings"
)

const UpdateArchiveLimit = 128 << 20

const updateBinaryLimit = 128 << 20

func ExtractUpdateBinary(archiveName, assetName, output string) error {
	if strings.HasSuffix(assetName, ".zip") {
		return extractWindowsUpdateBinary(archiveName, strings.TrimSuffix(assetName, ".zip")+"/zcode2api.exe", output)
	}
	archive, err := os.Open(archiveName)
	if err != nil {
		return err
	}
	defer archive.Close()
	compressed, err := gzip.NewReader(archive)
	if err != nil {
		return fmt.Errorf("发行包压缩格式无效")
	}
	defer compressed.Close()
	reader := tar.NewReader(io.LimitReader(compressed, 256<<20))
	expected := strings.TrimSuffix(assetName, ".tar.gz") + "/zcode2api"
	found := false
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("发行包内容无效")
		}
		if header.Name != expected {
			continue
		}
		if found || header.Typeflag != tar.TypeReg || header.Size <= 0 || header.Size > updateBinaryLimit {
			return fmt.Errorf("发行包内的可执行文件无效或重复")
		}
		found = true
		if err := writeUpdateBinary(output, reader, header.Size); err != nil {
			return err
		}
	}
	if !found {
		return fmt.Errorf("发行包中未找到当前平台程序")
	}
	return nil
}

func extractWindowsUpdateBinary(archiveName, expected, output string) error {
	archive, err := zip.OpenReader(archiveName)
	if err != nil {
		if archive != nil {
			archive.Close()
		}
		return fmt.Errorf("Windows 发行包格式无效")
	}
	defer archive.Close()
	var candidate *zip.File
	for _, entry := range archive.File {
		if strings.ReplaceAll(entry.Name, "\\", "/") != expected {
			continue
		}
		if candidate != nil || !entry.Mode().IsRegular() || entry.UncompressedSize64 == 0 || entry.UncompressedSize64 > updateBinaryLimit {
			return fmt.Errorf("发行包内的可执行文件无效或重复")
		}
		candidate = entry
	}
	if candidate == nil {
		return fmt.Errorf("发行包中未找到 Windows 程序")
	}
	reader, err := candidate.Open()
	if err != nil {
		return err
	}
	defer reader.Close()
	return writeUpdateBinary(output, reader, int64(candidate.UncompressedSize64))
}

func writeUpdateBinary(output string, reader io.Reader, size int64) error {
	file, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		return err
	}
	written, err := io.Copy(file, io.LimitReader(reader, size+1))
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil || closeErr != nil || written != size {
		return fmt.Errorf("发行包内程序解压不完整")
	}
	return nil
}

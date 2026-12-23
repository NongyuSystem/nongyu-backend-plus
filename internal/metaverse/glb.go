package metaverse

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"nongyu-backend-plus/internal/apperr"
)

const (
	glbMagic      uint32 = 0x46546C67 // "glTF" little-endian
	glbVersion2   uint32 = 2
	glbChunkJSON  uint32 = 0x4E4F534A // "JSON" little-endian
	glbHeaderSize        = 12
)

// GLBInfo 是校验 .glb 后提取的最小元信息。
type GLBInfo struct {
	SHA256        string
	SizeBytes     int64
	TriangleCount int
}

// gltfMinDoc 仅解析计数所需的最小字段，避免反序列化整棵树。
type gltfMinDoc struct {
	Accessors []struct {
		Count int `json:"count"`
	} `json:"accessors"`
	Meshes []struct {
		Primitives []struct {
			Indices    *int           `json:"indices"`
			Attributes map[string]int `json:"attributes"`
			Mode       *int           `json:"mode"` // 默认 4 = TRIANGLES
		} `json:"primitives"`
	} `json:"meshes"`
}

// ValidateGLB 校验二进制是否为合法 glTF 2.0 (.glb) 文件，并计算 sha256 与估算三角形数。
func ValidateGLB(data []byte, maxBytes int64) (GLBInfo, error) {
	if len(data) < glbHeaderSize {
		return GLBInfo{}, apperr.Errorf(apperr.CodeValidationFailed, "GLB 文件过短，非合法 glTF 2.0 格式")
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return GLBInfo{}, apperr.Errorf(apperr.CodePayloadTooLarge, "GLB 文件大小超出上限（最大 %d 字节）", maxBytes)
	}

	magic := binary.LittleEndian.Uint32(data[0:4])
	if magic != glbMagic {
		return GLBInfo{}, apperr.Errorf(apperr.CodeValidationFailed, "GLB 魔数非法，仅支持二进制 glTF 2.0 (.glb)")
	}
	version := binary.LittleEndian.Uint32(data[4:8])
	if version != glbVersion2 {
		return GLBInfo{}, apperr.Errorf(apperr.CodeValidationFailed, "仅支持 glTF 2.0，当前版本 %d", version)
	}
	declaredLen := binary.LittleEndian.Uint32(data[8:12])
	if int(declaredLen) != len(data) {
		return GLBInfo{}, apperr.Errorf(apperr.CodeValidationFailed, "GLB 头声明长度(%d)与实际大小(%d)不一致", declaredLen, len(data))
	}

	// 读取第一个 chunk，必须是 JSON chunk。
	if len(data) < glbHeaderSize+8 {
		return GLBInfo{}, apperr.Errorf(apperr.CodeValidationFailed, "GLB 缺少 JSON chunk")
	}
	chunkLen := binary.LittleEndian.Uint32(data[12:16])
	chunkType := binary.LittleEndian.Uint32(data[16:20])
	if chunkType != glbChunkJSON {
		return GLBInfo{}, apperr.Errorf(apperr.CodeValidationFailed, "GLB 首块必须为 JSON chunk")
	}
	chunkEnd := glbHeaderSize + 8 + uint64(chunkLen)
	if chunkEnd > uint64(len(data)) {
		return GLBInfo{}, apperr.Errorf(apperr.CodeValidationFailed, "GLB JSON chunk 越界")
	}
	jsonBytes := bytes.TrimSpace(data[glbHeaderSize+8 : chunkEnd])

	var doc gltfMinDoc
	if err := json.Unmarshal(jsonBytes, &doc); err != nil {
		return GLBInfo{}, apperr.Errorf(apperr.CodeValidationFailed, "GLB JSON chunk 解析失败：%s", err.Error())
	}

	triangles := estimateTriangles(doc)
	sum := sha256.Sum256(data)
	return GLBInfo{
		SHA256:        hex.EncodeToString(sum[:]),
		SizeBytes:     int64(len(data)),
		TriangleCount: triangles,
	}, nil
}

func estimateTriangles(doc gltfMinDoc) int {
	total := 0
	for _, m := range doc.Meshes {
		for _, p := range m.Primitives {
			if p.Mode != nil && *p.Mode != 4 {
				// 非 TRIANGLES 模式忽略简单计数。
				continue
			}
			var vertCount int
			if p.Indices != nil && *p.Indices >= 0 && *p.Indices < len(doc.Accessors) {
				vertCount = doc.Accessors[*p.Indices].Count
			} else if posIdx, ok := p.Attributes["POSITION"]; ok && posIdx >= 0 && posIdx < len(doc.Accessors) {
				vertCount = doc.Accessors[posIdx].Count
			}
			if vertCount > 0 {
				total += vertCount / 3
			}
		}
	}
	return total
}

// isValidSHA256 检查是否为 64 位小写 hex 字符串。
func isValidSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func formatAvatarObjectKey(userID int64, sha string) string {
	return fmt.Sprintf("metaverse/avatars/%d/%s.glb", userID, sha)
}

func formatChunkObjectKey(mapKey string, version int, chunkID string) string {
	return fmt.Sprintf("metaverse/maps/%s/v%d/%s.glb", mapKey, version, chunkID)
}

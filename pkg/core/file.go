package core

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"agentfs/pkg/storage"
)

// Storage layout constants.
const (
	// SmallFileThreshold is the largest file stored as a single blob. Files at
	// or below this size (including empty files) are one KindBlob object.
	SmallFileThreshold = 256 * 1024
	// CDCMIN / CDCAvgBits / CDCMax control gear-hash content-defined chunking
	// for files above SmallFileThreshold: minimum chunk 16KiB, average 64KiB
	// (mask 1<<16-1), maximum chunk 256KiB.
	CDCMIN     = 16 * 1024
	CDCAvgBits = 16
	CDCMax     = 256 * 1024

	// ChunkSize is the legacy fixed 4MiB chunk size used by v1 manifests and
	// legacy inline Entry.Chunks. New writes never use fixed-size chunking.
	ChunkSize = 4 << 20
)

// gearTable is a fixed, hard-coded table of pseudo-random uint64 values used
// by the gear rolling hash. It must never be generated from a random seed at
// runtime: chunk boundaries must be identical across process restarts.
var gearTable = [256]uint64{
	0x6e789e6aa1b965f4, 0x06c45d188009454f, 0xf88bb8a8724c81ec, 0x1b39896a51a8749b,
	0x53cb9f0c747ea2ea, 0x2c829abe1f4532e1, 0xc584133ac916ab3c, 0x3ee5789041c98ac3,
	0xf3b8488c368cb0a6, 0x657eecdd3cb13d09, 0xc2d326e0055bdef6, 0x8621a03fe0bbdb7b,
	0x8e1f7555983aa92f, 0xb54e0f1600cc4d19, 0x84bb3f97971d80ab, 0x7d29825c75521255,
	0xc3cf17102b7f7f86, 0x3466e9a083914f64, 0xd81a8d2b5a4485ac, 0xdb01602b100b9ed7,
	0xa9038a921825f10d, 0xedf5f1d90dca2f6a, 0x54496ad67bd2634c, 0xdd7c01d4f5407269,
	0x935e82f1db4c4f7b, 0x69b82ebc92233300, 0x40d29eb57de1d510, 0xa2f09dabb45c6316,
	0xee521d7a0f4d3872, 0xf16952ee72f3454f, 0x377d35dea8e40225, 0x0c7de8064963bab0,
	0x05582d37111ac529, 0xd254741f599dc6f7, 0x69630f7593d108c3, 0x417ef96181daa383,
	0x3c3c41a3b43343a1, 0x6e19905dcbe531df, 0x4fa9fa7324851729, 0x84eb4454a792922a,
	0x134f7096918175ce, 0x07dc930b302278a8, 0x12c015a97019e937, 0xcc06c31652ebf438,
	0xecee65630a691e37, 0x3e84ecb1763e79ad, 0x690ed476743aae49, 0x774615d7b1a1f2e1,
	0x22b353f04f4f52da, 0xe3ddd86ba71a5eb1, 0xdf268adeb6513356, 0x2098eb73d4367d77,
	0x03d6845323ce3c71, 0xc952c5620043c714, 0x9b196bca844f1705, 0x30260345dd9e0ec1,
	0xcf448a5882bb9698, 0xf4a578dccbc87656, 0xbfdeaed9a17b3c8f, 0xed79402d1d5c5d7b,
	0x55f070ab1cbbf170, 0x3e00a34929a88f1d, 0xe255b237b8bb18fb, 0x2a7b67af6c6ad50e,
	0x466d5e7f3e46f143, 0x42375cb399a4fc72, 0x8c8a1f148a8bb259, 0x32fcab5daed5bdfc,
	0x9e60398c8d8553c0, 0xee89cceb8c4064c0, 0xdb0215941d86a66f, 0x5ccde78203c367a8,
	0xf1bcbc6a1ec11786, 0xef054fceee954551, 0xdf82012d0555c6df, 0x292566ff72403c08,
	0xc4dd302a1bfa1137, 0xd85f219db5c554e1, 0x6a27ff807441bcd2, 0x96a573e9b48216e8,
	0x46a9fdac40bf0048, 0x3dd12464a0ee15b4, 0x451e521296a7eea1, 0x56e4398a98f8a0fd,
	0x7b7dc2160e3335a7, 0xc679ee0bebcb1cca, 0x928d6f2d7453424e, 0x1b38994205234c6d,
	0x8086d193a6f2b568, 0x21c6e26639ac2c65, 0xd9dccac414d23c6f, 0x91cd642057e00235,
	0x77fc607dc6589373, 0x05b8abe26dd3aee7, 0x12f6436ac376cc66, 0x64952424897b2307,
	0xee8c2baf6343e5c3, 0xdc4c613d9eba2304, 0x3505b7796bd1a506, 0x8176daf800a05f50,
	0x8bd8ff7a0385cdbc, 0x1a764a3cd78101da, 0xbe4d15bf6ca266ac, 0xa85e1f38bb2dc749,
	0x56759a968493cd8c, 0xf3a9bce7336bd182, 0x365b15013741519b, 0x1f7a44a6b109ac94,
	0x3521d628813cb177, 0x6a77afab0f7c9370, 0x179642d8cde95015, 0x5ef102a8fb354461,
	0xf51c504764ed82f2, 0xc58427f041ce6808, 0xfad8fc45c9643c37, 0xcf8682f9a70fa9c0,
	0x7e1b3b75a4005729, 0x992dd867927b52d8, 0x7fbd5db142f6791f, 0x370595aacab4adae,
	0xb1392dbdc5ab61d6, 0x9fea7dfc79d452d9, 0x40b12b120085641c, 0xa192afe3157c85d0,
	0xc847729f4e08f3a3, 0x6f1384a306c41fc2, 0x12d05c4045a39c19, 0x9899202fd20f0841,
	0xe9c7191857e774b8, 0x4eead809af5b0cc3, 0xe809acafa23864a4, 0x4da1edaba1d0f7bd,
	0x846eb9673349f8e4, 0x87bae55b86039fe8, 0x7f367b8bd953eff2, 0x3884700f650d04e1,
	0xbfe4b2ab46980cad, 0xc5fc89075299106c, 0x37b2fa361adea7cd, 0x7d75d813f04895b4,
	0x702f5b393f62c0e0, 0x0a3fc775f4ecf37f, 0xe4b23787a352437f, 0xf83fa245c34d6363,
	0xb99bcf040786cf50, 0x38b6ea0a0e6c9d8a, 0x093fdc76776e37e1, 0x1a75e6f76ba7eee8,
	0x442cdcfee9660c62, 0x22d58d35116b5e0b, 0x87d4a5180f6a3645, 0x589fb216bd82131b,
	0x91d031cad319aec0, 0xabecf76a553d320b, 0xb8686cb347612dcf, 0xfcab66337c0a77f5,
	0xac318214381ec437, 0x6eb7f0fca24494ae, 0xcf42861dcdc895a9, 0x4abad7a1586d7a91,
	0xc21b318dc2f49745, 0xd49474dc2acbd1f0, 0xb1d4873747c1c8e1, 0x5434dc8c7d015bf6,
	0xe1c486287511b6a9, 0xa8616df62e89a193, 0x31ce6319498d8347, 0xafd0b486123d6faa,
	0xe6495f5d102301eb, 0x0dc51ced17a43c52, 0x8bcbcde81355ef2d, 0x2412af73fdee7cfc,
	0xc8d589e486e29eed, 0x23390e8664517f89, 0x251ade58e8a6849d, 0xf8555dbd2e8f9cb0,
	0xcb417c3eef54f7c3, 0x8028f8e1aac3a919, 0x10e31052acf748a0, 0x2d886c073b1e1b78,
	0x972974d90df9faee, 0xbc1b7b38796893ba, 0x1958ed432070e652, 0xca5f297197a12dcc,
	0xe025a27375704f28, 0x418010a570a924fb, 0x9828e2941bfc419c, 0x4fbacd2f52b85c1f,
	0x33dd5b756211cc67, 0x23c8dfdd1db57ff0, 0x32f81801a1a8e901, 0x26884eac5ada36da,
	0xcaa82f9bb42e37d4, 0x19fb1a7491d6a7d1, 0x5aa0243aa357f38e, 0xb31d917809e447f0,
	0x3f9c197225215be0, 0xdc3c315a1e33c095, 0x3dd399ad533e80ac, 0x566f32cce8301d95,
	0xc880188083d9ba21, 0xb9cc357f3b0e7d2e, 0x0237d2123a8a8d6c, 0xbf636e9aa7cbf6bd,
	0xd7bd4284c4e2a6a7, 0xda2ebb47d50577a9, 0x90ba1c11b539087d, 0x44993d31552b4f57,
	0x32c2d6f80a8a8898, 0x450583ed7fb54b19, 0xec2b0b09e50ef3ef, 0xd918a0b6e2efd65c,
	0xe37a868d9785f572, 0x7d1a6118f2b0f37a, 0x9e2e3cc13b343439, 0xefd82c11212e37e8,
	0xaf89c05cd4fc75ed, 0x55bc16bb9697108e, 0x6c4701fa5db69bee, 0x9237338441daf445,
	0x248cf0831e81a5fc, 0xacc13557e77de273, 0x520970c25e06513a, 0x657329cb02987cab,
	0xa9b0b3366a4e55a8, 0xc4d06ca2f39acdd4, 0x5dce37d68170cde1, 0x5f1e44e77e1854c9,
	0x6883d452d55df899, 0x05c5bd62f1067032, 0xe680b683ce60fab0, 0x5dc9da3f286d18b1,
	0x94b4bf3ab85ed6d8, 0xce65f449e3acc5a3, 0x34b0209642cea639, 0xc14c3c771d904827,
	0x6addcee2bd9cdee5, 0xe24eed137ffbb613, 0x75dd58ef79963d1b, 0xfdb83ecf6cc24920,
	0x7a1d0057c57169fb, 0x339200f4feb62d07, 0xd33f4d4ac88469f4, 0x8226f234e68dfee4,
	0x320def4f2a105536, 0x7786f3b13aefc159, 0xb28225ac9df63ee2, 0x781b9d0376cc6044,
	0x05bd0115226c6ab6, 0xd302230207bdfdab, 0xdb898abd8e0d2933, 0x9e79a397ba00b9cc,
	0x89df84a5f0003ee8, 0x011f04f2a75fb9be, 0x5a5832bb47bcf19e, 0xcbdc6d34b7c7534d,
}

// FileMeta is the metadata returned by Read.
type FileMeta struct {
	ETag  string
	Mode  string
	Mtime int64
	Size  int64
}

// EntryInfo is the public listing/stat record for one path.
type EntryInfo struct {
	Path     string `json:"path"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	Size     int64  `json:"size"`
	Mode     string `json:"mode"`
	Mtime    int64  `json:"mtime"`
	ModeBits uint32 `json:"-"`
}

// WriteOptions controls PUT /file and core Write.
type WriteOptions struct {
	Mode        *uint32
	IfMatch     string
	IfNoneMatch string
}

// PutResult is returned by Write and Append.
type PutResult struct {
	Path       string `json:"path"`
	Bytes      int    `json:"bytes"`
	ETag       string `json:"etag"`
	Generation int64  `json:"generation"`
}

// SetAttrOptions controls chmod/truncate/utimes through SetAttr.
type SetAttrOptions struct {
	Mode  *uint32
	Size  *int64
	Mtime *int64
}

// manifestChunk is one chunk record in a v2 manifest.
type manifestChunk struct {
	Hash string `json:"hash"`
	Size int64  `json:"size"`
}

// manifestV2 is the manifest format for large files written by this version.
type manifestV2 struct {
	Version int             `json:"version"`
	Size    int64           `json:"size"`
	SHA256  string          `json:"sha256"`
	Chunks  []manifestChunk `json:"chunks"`
}

// manifestObj is the legacy v1 manifest (no version field, fixed 4MiB chunks).
// It is decoded for backwards compatibility only.
type manifestObj struct {
	Size   int64    `json:"size"`
	SHA256 string   `json:"sha256"`
	Chunks []string `json:"chunks"`
}

type manifestProbe struct {
	Version int `json:"version"`
}

// manifestInfo is the parsed, version-independent manifest representation.
type manifestInfo struct {
	Version int
	Size    int64
	SHA256  string
	Chunks  []manifestChunk
}

type fileBlobInfo struct {
	Size         int64
	BlobHash     string
	ManifestHash string
	ContentHash  string
}

func modeString(m uint32) string {
	return fmt.Sprintf("%04o", m&0o777)
}

func makeEntryInfo(path string, e *Entry) EntryInfo {
	size := e.Size
	if e.Type == TypeDir {
		size = 0
	} else if e.Type == TypeSymlink {
		size = int64(len(e.LinkTarget))
	}
	return EntryInfo{
		Path:     path,
		Name:     baseOf(path),
		Type:     e.Type,
		Size:     size,
		Mode:     modeString(e.Mode),
		Mtime:    e.Mtime,
		ModeBits: e.Mode & 0o777,
	}
}

// splitCDC splits data into content-defined chunks using a gear rolling hash.
// The first CDCMIN bytes of each chunk never trigger a cut; from then on a cut
// happens when (h & ((1<<CDCAvgBits)-1)) == 0, and CDCMax forces a cut.
func splitCDC(data []byte) [][]byte {
	const mask = (1 << CDCAvgBits) - 1
	chunks := make([][]byte, 0, len(data)/(CDCMIN*2)+1)
	for start := 0; start < len(data); {
		limit := start + CDCMax
		if limit > len(data) {
			limit = len(data)
		}
		end := limit
		var h uint64
		for i := start; i < limit; i++ {
			h = (h << 1) + gearTable[data[i]]
			n := i - start + 1
			if n < CDCMIN {
				continue
			}
			if n >= CDCMax || (h&mask) == 0 {
				end = i + 1
				break
			}
		}
		chunks = append(chunks, data[start:end])
		start = end
	}
	return chunks
}

// buildFileObjects stores data as a single blob when it is at most
// SmallFileThreshold bytes, otherwise as CDC chunks plus a manifest v2 object.
// It returns the object records that must be inserted in the same transaction
// as the new tree. Duplicate chunk hashes within the same file are written once.
func buildFileObjects(data []byte) (fileBlobInfo, []pendingObject) {
	fullHash := sha256Hex(data)
	if len(data) <= SmallFileThreshold {
		info := fileBlobInfo{
			Size:        int64(len(data)),
			BlobHash:    fullHash,
			ContentHash: fullHash,
		}
		objs := []pendingObject{{hash: fullHash, kind: storage.KindBlob, data: data}}
		return info, objs
	}
	parts := splitCDC(data)
	manifestChunks := make([]manifestChunk, 0, len(parts))
	objs := make([]pendingObject, 0, len(parts)+1)
	seen := make(map[string]bool, len(parts))
	for _, part := range parts {
		h := sha256Hex(part)
		manifestChunks = append(manifestChunks, manifestChunk{Hash: h, Size: int64(len(part))})
		if seen[h] {
			continue
		}
		seen[h] = true
		objs = append(objs, pendingObject{hash: h, kind: storage.KindBlob, data: part})
	}
	manifest := manifestV2{
		Version: 2,
		Size:    int64(len(data)),
		SHA256:  fullHash,
		Chunks:  manifestChunks,
	}
	manifestData, _ := json.Marshal(manifest)
	manifestHash := hashDomain("meta", manifestData)
	objs = append(objs, pendingObject{hash: manifestHash, kind: storage.KindMeta, data: manifestData})
	info := fileBlobInfo{
		Size:         int64(len(data)),
		ManifestHash: manifestHash,
		ContentHash:  fullHash,
	}
	return info, objs
}

// legacyChunkList converts a legacy []string chunk hash list (fixed ChunkSize
// offsets, last chunk sized by the remainder) into sized chunk records.
func legacyChunkList(size int64, hashes []string) ([]manifestChunk, error) {
	if size < 0 || len(hashes) == 0 {
		return nil, errInternal("invalid legacy chunk list")
	}
	remaining := size
	chunks := make([]manifestChunk, 0, len(hashes))
	for _, h := range hashes {
		if h == "" || remaining <= 0 {
			return nil, errInternal("invalid legacy chunk list")
		}
		sz := int64(ChunkSize)
		if sz > remaining {
			sz = remaining
		}
		chunks = append(chunks, manifestChunk{Hash: h, Size: sz})
		remaining -= sz
	}
	if remaining != 0 {
		return nil, errInternal("legacy chunk sizes do not match file size")
	}
	return chunks, nil
}

// parseManifestData decodes a v2 manifest or a legacy v1 manifest. Legacy
// manifests have no version field (or version 1) and a []string chunks list.
func parseManifestData(data []byte, label string) (manifestInfo, error) {
	var probe manifestProbe
	if err := json.Unmarshal(data, &probe); err != nil {
		return manifestInfo{}, errInternal("decode manifest for %s: %v", label, err)
	}
	switch probe.Version {
	case 0, 1:
		var m manifestObj
		if err := json.Unmarshal(data, &m); err != nil {
			return manifestInfo{}, errInternal("decode legacy manifest for %s: %v", label, err)
		}
		if m.Size < 0 {
			return manifestInfo{}, errInternal("legacy manifest has negative size for %s", label)
		}
		chunks, err := legacyChunkList(m.Size, m.Chunks)
		if err != nil {
			return manifestInfo{}, errInternal("legacy manifest for %s: %v", label, err)
		}
		return manifestInfo{Version: 1, Size: m.Size, SHA256: m.SHA256, Chunks: chunks}, nil
	case 2:
		var m manifestV2
		if err := json.Unmarshal(data, &m); err != nil {
			return manifestInfo{}, errInternal("decode manifest v2 for %s: %v", label, err)
		}
		if m.Size < 0 {
			return manifestInfo{}, errInternal("manifest v2 has negative size for %s", label)
		}
		var sum int64
		for _, c := range m.Chunks {
			if c.Hash == "" || c.Size <= 0 {
				return manifestInfo{}, errInternal("manifest v2 has invalid chunk for %s", label)
			}
			sum += c.Size
			if sum < 0 || sum > m.Size {
				return manifestInfo{}, errInternal("manifest v2 chunk sizes exceed size for %s", label)
			}
		}
		if sum != m.Size {
			return manifestInfo{}, errInternal("manifest v2 chunk sizes do not sum to size for %s", label)
		}
		return manifestInfo{Version: 2, Size: m.Size, SHA256: m.SHA256, Chunks: m.Chunks}, nil
	default:
		return manifestInfo{}, errInternal("unsupported manifest version %d for %s", probe.Version, label)
	}
}

func (w *Workspace) loadManifest(hash, name string) (manifestInfo, error) {
	obj, ok, err := w.getObject(hash)
	if err != nil {
		return manifestInfo{}, err
	}
	if !ok || obj.Kind != storage.KindMeta {
		return manifestInfo{}, errInternal("manifest %s missing for %s", hash, name)
	}
	if hashDomain("meta", obj.Data) != hash {
		return manifestInfo{}, errInternal("manifest integrity check failed for %s", name)
	}
	return parseManifestData(obj.Data, name)
}

// readChunkBlob fetches one chunk blob and verifies its size and sha256.
func (w *Workspace) readChunkBlob(c manifestChunk) ([]byte, error) {
	obj, ok, err := w.getObject(c.Hash)
	if err != nil {
		return nil, err
	}
	if !ok || obj.Kind != storage.KindBlob {
		return nil, errInternal("chunk %s missing", c.Hash)
	}
	if int64(len(obj.Data)) != c.Size || sha256Hex(obj.Data) != c.Hash {
		return nil, errInternal("chunk integrity check failed for %s", c.Hash)
	}
	return obj.Data, nil
}

// readChunkRange returns [offset, min(offset+length, total)) from a chunk list,
// fetching and verifying only the chunks intersecting that range.
func (w *Workspace) readChunkRange(chunks []manifestChunk, offset, length int64) ([]byte, error) {
	var total int64
	for _, c := range chunks {
		total += c.Size
	}
	if length == 0 || offset >= total {
		return []byte{}, nil
	}
	end := total
	if length < total-offset {
		end = offset + length
	}
	out := make([]byte, 0, end-offset)
	var pos int64
	for _, c := range chunks {
		cStart := pos
		cEnd := pos + c.Size
		pos = cEnd
		if cEnd <= offset {
			continue
		}
		if cStart >= end {
			break
		}
		data, err := w.readChunkBlob(c)
		if err != nil {
			return nil, err
		}
		from := int64(0)
		if offset > cStart {
			from = offset - cStart
		}
		to := c.Size
		if end < cEnd {
			to = end - cStart
		}
		out = append(out, data[from:to]...)
	}
	if int64(len(out)) != end-offset {
		return nil, errInternal("range read size mismatch")
	}
	return out, nil
}

// readChunksConcat fetches and verifies every chunk and concatenates them.
func (w *Workspace) readChunksConcat(chunks []manifestChunk) ([]byte, error) {
	var total int64
	for _, c := range chunks {
		total += c.Size
	}
	data := make([]byte, 0, total)
	for _, c := range chunks {
		part, err := w.readChunkBlob(c)
		if err != nil {
			return nil, err
		}
		data = append(data, part...)
	}
	return data, nil
}

func (w *Workspace) readEntryContent(e *Entry) ([]byte, error) {
	if e.Type != TypeFile {
		return nil, errInternal("entry %s is not a file", e.Name)
	}
	var data []byte
	if e.BlobHash != "" {
		obj, ok, err := w.getObject(e.BlobHash)
		if err != nil {
			return nil, err
		}
		if !ok || obj.Kind != storage.KindBlob {
			return nil, errInternal("blob %s missing for %s", e.BlobHash, e.Name)
		}
		data = obj.Data
	} else if e.ManifestHash != "" {
		man, err := w.loadManifest(e.ManifestHash, e.Name)
		if err != nil {
			return nil, err
		}
		if man.Size != e.Size {
			return nil, errInternal("manifest size mismatch for %s", e.Name)
		}
		if man.SHA256 != "" && man.SHA256 != e.ContentHash {
			return nil, errInternal("manifest content hash mismatch for %s", e.Name)
		}
		data, err = w.readChunksConcat(man.Chunks)
		if err != nil {
			return nil, err
		}
	} else if len(e.Chunks) > 0 {
		chunks, err := legacyChunkList(e.Size, e.Chunks)
		if err != nil {
			return nil, errInternal("legacy chunks for %s: %v", e.Name, err)
		}
		data, err = w.readChunksConcat(chunks)
		if err != nil {
			return nil, err
		}
	} else if e.Size == 0 {
		data = []byte{}
	} else {
		return nil, errInternal("file %s has no blob data", e.Name)
	}
	if int64(len(data)) != e.Size || sha256Hex(data) != e.ContentHash {
		return nil, errInternal("blob integrity check failed for %s", e.Name)
	}
	return data, nil
}

func checkFileConditions(exists bool, curETag, ifMatch, ifNoneMatch string) error {
	if ifMatch != "" {
		im := NormalizeETag(ifMatch)
		if !exists {
			return errConflict("")
		}
		if im != "*" && im != curETag {
			return errConflict(curETag)
		}
	}
	if ifNoneMatch != "" {
		inm := NormalizeETag(ifNoneMatch)
		if inm == "*" {
			if exists {
				return errConflict(curETag)
			}
		} else if exists && inm == curETag {
			return errConflict(curETag)
		}
	}
	return nil
}

// checkWriteAccessLocked is the shared body of Manager.CheckWriteAccess and
// Branch.CheckWriteAccess. Callers resolve w (and hold no lock on entry); this
// helper takes the workspace read lock while looking up branchName's root.
func checkWriteAccess(w *Workspace, branchName, rel string) error {
	p, err := NormPath(rel)
	if err != nil {
		return err
	}
	if p == "" {
		return errInvalidPath("path is required")
	}
	if hitsReadonly(w.readonly, p) {
		return errReadonly("path is under a read-only prefix: %s", p)
	}
	w.mu.RLock()
	bs, err := w.branchLocked(branchName)
	if err != nil {
		w.mu.RUnlock()
		return err
	}
	root := bs.root
	w.mu.RUnlock()
	canonical, _, err := resolvePath(root, p, true)
	if err != nil {
		return err
	}
	if canonical != "" && hitsReadonly(w.readonly, canonical) {
		return errReadonly("path is under a read-only prefix: %s", canonical)
	}
	return nil
}

// CheckWriteAccess reports whether rel (after virtual symlink resolution) is
// writable under the workspace's readonly_prefixes on the main branch. FUSE
// uses it on Open to return EROFS before creating a writable handle.
func (m *Manager) CheckWriteAccess(id, rel string) error {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return err
	}
	return checkWriteAccess(w, BranchMain, rel)
}

// CheckWriteAccess reports whether rel (after virtual symlink resolution) is
// writable under the workspace's readonly_prefixes on branch b. The check uses
// b's own tree for symlink resolution and returns branch_not_found if b was
// deleted.
func (b *Branch) CheckWriteAccess(rel string) error {
	return checkWriteAccess(b.w, b.name, rel)
}

// lookupFileEntry resolves rel to a regular file on branch b under the
// workspace read lock and returns a snapshot copy of its Entry plus FileMeta.
func (b *Branch) lookupFileEntry(rel string) (*Entry, FileMeta, error) {
	w := b.w
	p, err := NormPath(rel)
	if err != nil {
		return nil, FileMeta{}, err
	}
	w.mu.RLock()
	bs, err := w.branchLocked(b.name)
	if err != nil {
		w.mu.RUnlock()
		return nil, FileMeta{}, err
	}
	root := bs.root
	w.mu.RUnlock()
	canonical, e, err := resolvePath(root, p, true)
	if err != nil {
		return nil, FileMeta{}, err
	}
	if canonical == "" {
		return nil, FileMeta{}, errIsDir("path is a directory")
	}
	if e == nil {
		return nil, FileMeta{}, errNotFound("file not found: %s", canonical)
	}
	if e.Type == TypeDir {
		return nil, FileMeta{}, errIsDir("path is a directory: %s", canonical)
	}
	if e.Type != TypeFile {
		return nil, FileMeta{}, errInvalidPath("not a regular file: %s", canonical)
	}
	entryCopy := *e
	meta := FileMeta{
		ETag:  entryCopy.ContentHash,
		Mode:  modeString(entryCopy.Mode),
		Mtime: entryCopy.Mtime,
		Size:  entryCopy.Size,
	}
	return &entryCopy, meta, nil
}

// Read returns the current content and metadata of a file on branch b. It
// resolves the path against the live in-memory branch root under a read lock.
func (b *Branch) Read(rel string) ([]byte, FileMeta, error) {
	entryCopy, meta, err := b.lookupFileEntry(rel)
	if err != nil {
		return nil, FileMeta{}, err
	}
	data, err := b.w.readEntryContent(entryCopy)
	if err != nil {
		return nil, FileMeta{}, err
	}
	return data, meta, nil
}

// ReadRange returns the file bytes in [offset, min(offset+length, size)) on
// branch b. A length <= 0 or offset >= size yields an empty slice; negative
// offset/length is a 400 error.
func (b *Branch) ReadRange(rel string, offset, length int64) ([]byte, FileMeta, error) {
	w := b.w
	e, meta, err := b.lookupFileEntry(rel)
	if err != nil {
		return nil, FileMeta{}, err
	}
	if offset < 0 || length < 0 {
		return nil, FileMeta{}, errf(400, "invalid_range", "invalid range offset=%d length=%d", offset, length)
	}
	if length == 0 || offset >= e.Size {
		return []byte{}, meta, nil
	}
	switch {
	case e.BlobHash != "":
		obj, ok, err := w.getObject(e.BlobHash)
		if err != nil {
			return nil, FileMeta{}, err
		}
		if !ok || obj.Kind != storage.KindBlob {
			return nil, FileMeta{}, errInternal("blob %s missing for %s", e.BlobHash, e.Name)
		}
		if int64(len(obj.Data)) != e.Size || sha256Hex(obj.Data) != e.BlobHash {
			return nil, FileMeta{}, errInternal("blob integrity check failed for %s", e.Name)
		}
		end := e.Size
		if length < e.Size-offset {
			end = offset + length
		}
		return obj.Data[offset:end], meta, nil
	case e.ManifestHash != "":
		man, err := w.loadManifest(e.ManifestHash, e.Name)
		if err != nil {
			return nil, FileMeta{}, err
		}
		if man.Size != e.Size {
			return nil, FileMeta{}, errInternal("manifest size mismatch for %s", e.Name)
		}
		data, err := w.readChunkRange(man.Chunks, offset, length)
		if err != nil {
			return nil, FileMeta{}, err
		}
		return data, meta, nil
	case len(e.Chunks) > 0:
		chunks, err := legacyChunkList(e.Size, e.Chunks)
		if err != nil {
			return nil, FileMeta{}, errInternal("legacy chunks for %s: %v", e.Name, err)
		}
		data, err := w.readChunkRange(chunks, offset, length)
		if err != nil {
			return nil, FileMeta{}, err
		}
		return data, meta, nil
	case e.Size == 0:
		return []byte{}, meta, nil
	default:
		return nil, FileMeta{}, errInternal("file %s has no blob data", e.Name)
	}
}

// Write atomically replaces (or creates) a file on branch b. It preserves the
// existing file's mode when opts.Mode is nil, auto-creates missing parent
// directories with mode 0755, checks If-Match/If-None-Match under the
// workspace lock, and commits blobs + tree + commit + branch in one transaction.
func (b *Branch) Write(rel string, data []byte, opts WriteOptions) (PutResult, error) {
	w := b.w
	p, err := NormPath(rel)
	if err != nil {
		return PutResult{}, err
	}
	if p == "" {
		return PutResult{}, errInvalidPath("path is required")
	}

	bs, ticket, err := w.m.lockBranchForWrite(w, b.name)
	if err != nil {
		return PutResult{}, err
	}
	defer w.mu.Unlock()
	if hitsReadonly(w.readonly, p) {
		return PutResult{}, errReadonly("path is under a read-only prefix: %s", p)
	}

	canonical, existing, err := resolvePath(bs.root, p, true)
	if err != nil {
		return PutResult{}, err
	}
	if canonical == "" {
		return PutResult{}, errInvalidPath("path is required")
	}
	if hitsReadonly(w.readonly, canonical) {
		return PutResult{}, errReadonly("path is under a read-only prefix: %s", canonical)
	}
	if existing != nil && existing.Type == TypeDir {
		return PutResult{}, errf(409, "is_dir", "path is a directory: %s", canonical)
	}
	exists := existing != nil
	curETag := ""
	if exists {
		if existing.Type != TypeFile {
			return PutResult{}, errInvalidPath("path is not a regular file: %s", canonical)
		}
		curETag = existing.ContentHash
	}
	if err := checkFileConditions(exists, curETag, opts.IfMatch, opts.IfNoneMatch); err != nil {
		return PutResult{}, err
	}

	mode := uint32(0o644)
	if exists {
		mode = existing.Mode
	}
	if opts.Mode != nil {
		mode = *opts.Mode & 0o777
	}
	now := time.Now().Unix()
	info, pending := buildFileObjects(data)
	e := &Entry{
		Name:         baseOf(canonical),
		Type:         TypeFile,
		Mode:         mode,
		Mtime:        now,
		Size:         info.Size,
		BlobHash:     info.BlobHash,
		ManifestHash: info.ManifestHash,
		ContentHash:  info.ContentHash,
	}
	newRoot, err := mutateParent(bs.root, splitPath(parentOf(canonical)), now, true, func(parent *Tree) (*Tree, error) {
		return parent.withEntry(baseOf(canonical), e), nil
	})
	if err != nil {
		return PutResult{}, err
	}
	if err := w.commitBranchLocked(bs, ticket, newRoot, pending, ""); err != nil {
		return PutResult{}, err
	}
	return PutResult{
		Path:       canonical,
		Bytes:      len(data),
		ETag:       info.ContentHash,
		Generation: bs.generation,
	}, nil
}

// Append atomically appends data to the current content of rel on branch b
// (creating the file if missing), committing the new content as one generation.
func (b *Branch) Append(rel string, data []byte, mode *uint32) (PutResult, error) {
	w := b.w
	p, err := NormPath(rel)
	if err != nil {
		return PutResult{}, err
	}
	if p == "" {
		return PutResult{}, errInvalidPath("path is required")
	}

	bs, ticket, err := w.m.lockBranchForWrite(w, b.name)
	if err != nil {
		return PutResult{}, err
	}
	defer w.mu.Unlock()
	if hitsReadonly(w.readonly, p) {
		return PutResult{}, errReadonly("path is under a read-only prefix: %s", p)
	}

	canonical, existing, err := resolvePath(bs.root, p, true)
	if err != nil {
		return PutResult{}, err
	}
	if canonical == "" {
		return PutResult{}, errInvalidPath("path is required")
	}
	if hitsReadonly(w.readonly, canonical) {
		return PutResult{}, errReadonly("path is under a read-only prefix: %s", canonical)
	}
	if existing != nil && existing.Type == TypeDir {
		return PutResult{}, errf(409, "is_dir", "path is a directory: %s", canonical)
	}
	var base []byte
	modeVal := uint32(0o644)
	if existing != nil {
		if existing.Type != TypeFile {
			return PutResult{}, errInvalidPath("path is not a regular file: %s", canonical)
		}
		base, err = w.readEntryContent(existing)
		if err != nil {
			return PutResult{}, err
		}
		modeVal = existing.Mode
	}
	if mode != nil {
		modeVal = *mode & 0o777
	}
	newData := make([]byte, 0, len(base)+len(data))
	newData = append(newData, base...)
	newData = append(newData, data...)

	now := time.Now().Unix()
	info, pending := buildFileObjects(newData)
	e := &Entry{
		Name:         baseOf(canonical),
		Type:         TypeFile,
		Mode:         modeVal,
		Mtime:        now,
		Size:         info.Size,
		BlobHash:     info.BlobHash,
		ManifestHash: info.ManifestHash,
		ContentHash:  info.ContentHash,
	}
	newRoot, err := mutateParent(bs.root, splitPath(parentOf(canonical)), now, true, func(parent *Tree) (*Tree, error) {
		return parent.withEntry(baseOf(canonical), e), nil
	})
	if err != nil {
		return PutResult{}, err
	}
	if err := w.commitBranchLocked(bs, ticket, newRoot, pending, ""); err != nil {
		return PutResult{}, err
	}
	return PutResult{
		Path:       canonical,
		Bytes:      len(data),
		ETag:       info.ContentHash,
		Generation: bs.generation,
	}, nil
}

// Stat returns metadata for a path on branch b. follow controls whether a
// final symlink is followed. The branch root is reported as a directory.
func (b *Branch) Stat(rel string, follow bool) (EntryInfo, error) {
	w := b.w
	p, err := NormPath(rel)
	if err != nil {
		return EntryInfo{}, err
	}
	w.mu.RLock()
	bs, err := w.branchLocked(b.name)
	if err != nil {
		w.mu.RUnlock()
		return EntryInfo{}, err
	}
	root := bs.root
	w.mu.RUnlock()
	if p == "" {
		return EntryInfo{
			Path:     "",
			Name:     "",
			Type:     TypeDir,
			Size:     0,
			Mode:     modeString(0o755),
			Mtime:    int64(w.createdAt),
			ModeBits: 0o755,
		}, nil
	}
	canonical, e, err := resolvePath(root, p, follow)
	if err != nil {
		return EntryInfo{}, err
	}
	if canonical == "" {
		return EntryInfo{
			Path:     "",
			Name:     "",
			Type:     TypeDir,
			Size:     0,
			Mode:     modeString(0o755),
			Mtime:    int64(w.createdAt),
			ModeBits: 0o755,
		}, nil
	}
	if e == nil {
		return EntryInfo{}, errNotFound("path not found: %s", canonical)
	}
	return makeEntryInfo(canonical, e), nil
}

func (b *Branch) list(rel string, recursive bool) ([]EntryInfo, error) {
	w := b.w
	p, err := NormPath(rel)
	if err != nil {
		return nil, err
	}
	w.mu.RLock()
	bs, err := w.branchLocked(b.name)
	if err != nil {
		w.mu.RUnlock()
		return nil, err
	}
	root := bs.root
	w.mu.RUnlock()

	canonical, e, err := resolvePath(root, p, true)
	if err != nil {
		return nil, err
	}
	var (
		dir    *Tree
		prefix string
	)
	if canonical == "" {
		dir = root
		prefix = ""
	} else {
		if e == nil {
			return nil, errNotFound("path not found: %s", canonical)
		}
		if e.Type != TypeDir || e.Dir == nil {
			return nil, errNotDir("path is not a directory: %s", canonical)
		}
		dir = e.Dir
		prefix = canonical
	}

	out := make([]EntryInfo, 0)
	var walk func(t *Tree, base string)
	walk = func(t *Tree, base string) {
		for _, name := range t.sortedNames() {
			ent := t.entries[name]
			full := childPath(base, name)
			out = append(out, makeEntryInfo(full, ent))
			if recursive && ent.Type == TypeDir && ent.Dir != nil {
				walk(ent.Dir, full)
			}
		}
	}
	if recursive {
		walk(dir, prefix)
		sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	} else {
		for _, name := range dir.sortedNames() {
			ent := dir.entries[name]
			out = append(out, makeEntryInfo(childPath(prefix, name), ent))
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	}
	return out, nil
}

// List returns the direct children of rel on branch b sorted by path.
func (b *Branch) List(rel string) ([]EntryInfo, error) {
	return b.list(rel, false)
}

// Tree returns all descendants of rel (excluding rel itself) on branch b
// sorted by path.
func (b *Branch) Tree(rel string) ([]EntryInfo, error) {
	return b.list(rel, true)
}

// Delete removes a file, symlink or directory on branch b. Non-empty
// directories require recursive=true. Deleting the root is rejected.
func (b *Branch) Delete(rel string, recursive bool) error {
	w := b.w
	p, err := NormPath(rel)
	if err != nil {
		return err
	}
	if p == "" {
		return errInvalidPath("refusing to delete workspace root")
	}
	bs, ticket, err := w.m.lockBranchForWrite(w, b.name)
	if err != nil {
		return err
	}
	defer w.mu.Unlock()
	if hitsReadonly(w.readonly, p) {
		return errReadonly("path is under a read-only prefix: %s", p)
	}
	canonical, e, err := resolvePath(bs.root, p, false)
	if err != nil {
		return err
	}
	if canonical == "" {
		return errInvalidPath("refusing to delete workspace root")
	}
	if hitsReadonly(w.readonly, canonical) {
		return errReadonly("path is under a read-only prefix: %s", canonical)
	}
	if e == nil {
		return errNotFound("path not found: %s", canonical)
	}
	if e.Type == TypeDir && e.Dir != nil && len(e.Dir.entries) > 0 && !recursive {
		return errf(409, "dir_not_empty", "directory not empty: %s", canonical)
	}
	now := time.Now().Unix()
	newRoot, err := mutateParent(bs.root, splitPath(parentOf(canonical)), now, false, func(parent *Tree) (*Tree, error) {
		return parent.withoutEntry(baseOf(canonical)), nil
	})
	if err != nil {
		return err
	}
	return w.commitBranchLocked(bs, ticket, newRoot, nil, "")
}

// Move atomically renames from to to on branch b (single COW commit,
// generation +1). Missing destination parents are created with mode 0755.
func (b *Branch) Move(from, to string, overwrite bool) error {
	w := b.w
	fp, err := NormPath(from)
	if err != nil {
		return err
	}
	tp, err := NormPath(to)
	if err != nil {
		return err
	}
	if fp == "" || tp == "" {
		return errInvalidPath("from and to must not be the workspace root")
	}
	bs, ticket, err := w.m.lockBranchForWrite(w, b.name)
	if err != nil {
		return err
	}
	defer w.mu.Unlock()
	if hitsReadonly(w.readonly, fp) || hitsReadonly(w.readonly, tp) {
		return errReadonly("path is under a read-only prefix")
	}

	fcanon, fe, err := resolvePath(bs.root, fp, false)
	if err != nil {
		return err
	}
	tcanon, te, err := resolvePath(bs.root, tp, false)
	if err != nil {
		return err
	}
	if fcanon == "" || tcanon == "" {
		return errInvalidPath("from and to must not be the workspace root")
	}
	if hitsReadonly(w.readonly, fcanon) || hitsReadonly(w.readonly, tcanon) {
		return errReadonly("path is under a read-only prefix")
	}
	if fe == nil {
		return errNotFound("source not found: %s", fcanon)
	}
	if fcanon == tcanon {
		return nil
	}
	if fe.Type == TypeDir && strings.HasPrefix(tcanon, fcanon+"/") {
		return errInvalidPath("cannot move a directory into itself")
	}
	if te != nil && !overwrite {
		return errAlreadyExists("destination already exists: %s", tcanon)
	}
	now := time.Now().Unix()

	// 1. Remove the source entry.
	r1, err := mutateParent(bs.root, splitPath(parentOf(fcanon)), now, false, func(parent *Tree) (*Tree, error) {
		return parent.withoutEntry(baseOf(fcanon)), nil
	})
	if err != nil {
		return err
	}
	// 2. Remove the destination entry when overwriting.
	r2 := r1
	if te != nil {
		r2, err = mutateParent(r1, splitPath(parentOf(tcanon)), now, false, func(parent *Tree) (*Tree, error) {
			return parent.withoutEntry(baseOf(tcanon)), nil
		})
		if err != nil {
			return err
		}
	}
	// 3. Insert the moved entry at the destination (creating parents).
	moved := *fe
	moved.Name = baseOf(tcanon)
	r3, err := mutateParent(r2, splitPath(parentOf(tcanon)), now, true, func(parent *Tree) (*Tree, error) {
		return parent.withEntry(baseOf(tcanon), &moved), nil
	})
	if err != nil {
		return err
	}
	return w.commitBranchLocked(bs, ticket, r3, nil, "")
}

// Mkdir creates a directory whose parent must already exist on branch b.
func (b *Branch) Mkdir(rel string, mode uint32) error {
	w := b.w
	p, err := NormPath(rel)
	if err != nil {
		return err
	}
	if p == "" {
		return errInvalidPath("path is required")
	}
	bs, ticket, err := w.m.lockBranchForWrite(w, b.name)
	if err != nil {
		return err
	}
	defer w.mu.Unlock()
	if hitsReadonly(w.readonly, p) {
		return errReadonly("path is under a read-only prefix: %s", p)
	}
	canonical, e, err := resolvePath(bs.root, p, false)
	if err != nil {
		return err
	}
	if canonical == "" {
		return errInvalidPath("path is required")
	}
	if hitsReadonly(w.readonly, canonical) {
		return errReadonly("path is under a read-only prefix: %s", canonical)
	}
	if e != nil {
		return errAlreadyExists("path already exists: %s", canonical)
	}
	now := time.Now().Unix()
	ent := &Entry{
		Name:  baseOf(canonical),
		Type:  TypeDir,
		Mode:  mode & 0o777,
		Mtime: now,
		Dir:   newTree(),
	}
	newRoot, err := mutateParent(bs.root, splitPath(parentOf(canonical)), now, false, func(parent *Tree) (*Tree, error) {
		return parent.withEntry(baseOf(canonical), ent), nil
	})
	if err != nil {
		return err
	}
	return w.commitBranchLocked(bs, ticket, newRoot, nil, "")
}

// Symlink creates a virtual symlink on branch b at linkRel pointing at target.
func (b *Branch) Symlink(target, linkRel string) error {
	if target == "" || strings.ContainsRune(target, 0) {
		return errInvalidPath("invalid symlink target")
	}
	w := b.w
	p, err := NormPath(linkRel)
	if err != nil {
		return err
	}
	if p == "" {
		return errInvalidPath("path is required")
	}
	bs, ticket, err := w.m.lockBranchForWrite(w, b.name)
	if err != nil {
		return err
	}
	defer w.mu.Unlock()
	if hitsReadonly(w.readonly, p) {
		return errReadonly("path is under a read-only prefix: %s", p)
	}
	canonical, e, err := resolvePath(bs.root, p, false)
	if err != nil {
		return err
	}
	if canonical == "" {
		return errInvalidPath("path is required")
	}
	if hitsReadonly(w.readonly, canonical) {
		return errReadonly("path is under a read-only prefix: %s", canonical)
	}
	if e != nil {
		return errAlreadyExists("path already exists: %s", canonical)
	}
	now := time.Now().Unix()
	ent := &Entry{
		Name:       baseOf(canonical),
		Type:       TypeSymlink,
		Mode:       0o777,
		Mtime:      now,
		Size:       int64(len(target)),
		LinkTarget: target,
	}
	newRoot, err := mutateParent(bs.root, splitPath(parentOf(canonical)), now, false, func(parent *Tree) (*Tree, error) {
		return parent.withEntry(baseOf(canonical), ent), nil
	})
	if err != nil {
		return err
	}
	return w.commitBranchLocked(bs, ticket, newRoot, nil, "")
}

// Readlink returns the stored target of a symlink on branch b.
func (b *Branch) Readlink(rel string) (string, error) {
	w := b.w
	p, err := NormPath(rel)
	if err != nil {
		return "", err
	}
	if p == "" {
		return "", errInvalidPath("path is required")
	}
	w.mu.RLock()
	bs, err := w.branchLocked(b.name)
	if err != nil {
		w.mu.RUnlock()
		return "", err
	}
	root := bs.root
	w.mu.RUnlock()
	_, e, err := resolvePath(root, p, false)
	if err != nil {
		return "", err
	}
	if e == nil {
		return "", errNotFound("path not found: %s", p)
	}
	if e.Type != TypeSymlink {
		return "", errf(400, "not_symlink", "path is not a symlink: %s", p)
	}
	return e.LinkTarget, nil
}

// containedLinkTarget is the shared body of Manager.ContainedLinkTarget and
// Branch.ContainedLinkTarget. It resolves branchName's root under the workspace
// read lock before rewriting the symlink target.
func containedLinkTarget(w *Workspace, branchName, rel string) (string, error) {
	p, err := NormPath(rel)
	if err != nil {
		return "", err
	}
	if p == "" {
		return "", errInvalidPath("path is required")
	}
	w.mu.RLock()
	bs, err := w.branchLocked(branchName)
	if err != nil {
		w.mu.RUnlock()
		return "", err
	}
	root := bs.root
	w.mu.RUnlock()
	linkPath, e, err := resolvePath(root, p, false)
	if err != nil {
		return "", err
	}
	if e == nil {
		return "", errNotFound("path not found: %s", p)
	}
	if e.Type != TypeSymlink {
		return "", errf(400, "not_symlink", "path is not a symlink: %s", p)
	}
	targetPath, _, err := resolvePath(root, linkPath, true)
	if err != nil {
		return "", err
	}
	from := splitPath(parentOf(linkPath))
	to := splitPath(targetPath)
	common := 0
	for common < len(from) && common < len(to) && from[common] == to[common] {
		common++
	}
	out := make([]string, 0, len(from)-common+len(to)-common)
	for i := common; i < len(from); i++ {
		out = append(out, "..")
	}
	out = append(out, to[common:]...)
	if len(out) == 0 {
		return ".", nil
	}
	return strings.Join(out, "/"), nil
}

// ContainedLinkTarget returns the target of the symlink at rel on the main
// branch rewritten as a workspace-contained relative path. FUSE uses this.
func (m *Manager) ContainedLinkTarget(id, rel string) (string, error) {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return "", err
	}
	return containedLinkTarget(w, BranchMain, rel)
}

// ContainedLinkTarget returns the target of the symlink at rel on branch b
// rewritten as a workspace-contained relative path. FUSE uses this.
func (b *Branch) ContainedLinkTarget(rel string) (string, error) {
	return containedLinkTarget(b.w, b.name, rel)
}

// SetAttr applies chmod/truncate/utimes on branch b in a single COW commit.
func (b *Branch) SetAttr(rel string, opts SetAttrOptions) error {
	w := b.w
	p, err := NormPath(rel)
	if err != nil {
		return err
	}
	if p == "" {
		return errInvalidPath("cannot change attributes of workspace root")
	}
	if opts.Size != nil && *opts.Size < 0 {
		return errBadRequest("negative size")
	}
	bs, ticket, err := w.m.lockBranchForWrite(w, b.name)
	if err != nil {
		return err
	}
	defer w.mu.Unlock()
	if hitsReadonly(w.readonly, p) {
		return errReadonly("path is under a read-only prefix: %s", p)
	}
	canonical, e, err := resolvePath(bs.root, p, true)
	if err != nil {
		return err
	}
	if canonical == "" {
		return errInvalidPath("cannot change attributes of workspace root")
	}
	if hitsReadonly(w.readonly, canonical) {
		return errReadonly("path is under a read-only prefix: %s", canonical)
	}
	if e == nil {
		return errNotFound("path not found: %s", canonical)
	}
	now := time.Now().Unix()
	ne := *e
	changed := false
	var pending []pendingObject

	if opts.Mode != nil {
		if e.Type == TypeDir || e.Type == TypeFile {
			ne.Mode = *opts.Mode & 0o777
			changed = true
		}
	}
	if opts.Size != nil {
		if e.Type == TypeDir {
			return errIsDir("cannot truncate a directory: %s", canonical)
		}
		if e.Type != TypeFile {
			return errInvalidPath("not a regular file: %s", canonical)
		}
		data, err := w.readEntryContent(e)
		if err != nil {
			return err
		}
		newSize := *opts.Size
		if newSize < int64(len(data)) {
			data = data[:newSize]
		} else if newSize > int64(len(data)) {
			grown := make([]byte, newSize)
			copy(grown, data)
			data = grown
		}
		info, objs := buildFileObjects(data)
		ne.Size = info.Size
		ne.BlobHash = info.BlobHash
		ne.Chunks = nil
		ne.ManifestHash = info.ManifestHash
		ne.ContentHash = info.ContentHash
		ne.Mtime = now
		pending = objs
		changed = true
	}
	if opts.Mtime != nil {
		ne.Mtime = *opts.Mtime
		changed = true
	}
	if !changed {
		return nil
	}
	newRoot, err := mutateParent(bs.root, splitPath(parentOf(canonical)), now, false, func(parent *Tree) (*Tree, error) {
		return parent.withEntry(baseOf(canonical), &ne), nil
	})
	if err != nil {
		return err
	}
	return w.commitBranchLocked(bs, ticket, newRoot, pending, "")
}

// Truncate is a convenience wrapper around SetAttr(size) on branch b.
func (b *Branch) Truncate(rel string, size int64) error {
	return b.SetAttr(rel, SetAttrOptions{Size: &size})
}

// The Manager methods below preserve the v0 API and operate on the main
// branch by delegating to the shared Branch implementation.

func (m *Manager) Read(id, rel string) ([]byte, FileMeta, error) {
	br, err := m.Branch(id, "")
	if err != nil {
		return nil, FileMeta{}, err
	}
	return br.Read(rel)
}

func (m *Manager) ReadRange(id, rel string, offset, length int64) ([]byte, FileMeta, error) {
	br, err := m.Branch(id, "")
	if err != nil {
		return nil, FileMeta{}, err
	}
	return br.ReadRange(rel, offset, length)
}

func (m *Manager) Write(id, rel string, data []byte, opts WriteOptions) (PutResult, error) {
	br, err := m.Branch(id, "")
	if err != nil {
		return PutResult{}, err
	}
	return br.Write(rel, data, opts)
}

func (m *Manager) Append(id, rel string, data []byte, mode *uint32) (PutResult, error) {
	br, err := m.Branch(id, "")
	if err != nil {
		return PutResult{}, err
	}
	return br.Append(rel, data, mode)
}

func (m *Manager) Stat(id, rel string, follow bool) (EntryInfo, error) {
	br, err := m.Branch(id, "")
	if err != nil {
		return EntryInfo{}, err
	}
	return br.Stat(rel, follow)
}

func (m *Manager) List(id, rel string) ([]EntryInfo, error) {
	br, err := m.Branch(id, "")
	if err != nil {
		return nil, err
	}
	return br.List(rel)
}

func (m *Manager) Tree(id, rel string) ([]EntryInfo, error) {
	br, err := m.Branch(id, "")
	if err != nil {
		return nil, err
	}
	return br.Tree(rel)
}

func (m *Manager) Delete(id, rel string, recursive bool) error {
	br, err := m.Branch(id, "")
	if err != nil {
		return err
	}
	return br.Delete(rel, recursive)
}

func (m *Manager) Move(id, from, to string, overwrite bool) error {
	br, err := m.Branch(id, "")
	if err != nil {
		return err
	}
	return br.Move(from, to, overwrite)
}

func (m *Manager) Mkdir(id, rel string, mode uint32) error {
	br, err := m.Branch(id, "")
	if err != nil {
		return err
	}
	return br.Mkdir(rel, mode)
}

func (m *Manager) Symlink(id, target, linkRel string) error {
	br, err := m.Branch(id, "")
	if err != nil {
		return err
	}
	return br.Symlink(target, linkRel)
}

func (m *Manager) Readlink(id, rel string) (string, error) {
	br, err := m.Branch(id, "")
	if err != nil {
		return "", err
	}
	return br.Readlink(rel)
}

func (m *Manager) SetAttr(id, rel string, opts SetAttrOptions) error {
	br, err := m.Branch(id, "")
	if err != nil {
		return err
	}
	return br.SetAttr(rel, opts)
}

func (m *Manager) Truncate(id, rel string, size int64) error {
	br, err := m.Branch(id, "")
	if err != nil {
		return err
	}
	return br.Truncate(rel, size)
}

package main

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// makeICO 拼一个最小但合法的 .ico，含 n 张图，第 i 张的内容是 i+1 个 0xAB 字节。
//
// 内容不是真实图像数据 —— mksyso 不解析图像本身，只搬运字节，
// 用可预测的填充反而更容易验证搬对了位置。
func makeICO(t *testing.T, n int) []byte {
	t.Helper()

	var dir bytes.Buffer
	binary.Write(&dir, binary.LittleEndian, uint16(0))
	binary.Write(&dir, binary.LittleEndian, uint16(1))
	binary.Write(&dir, binary.LittleEndian, uint16(n))

	// 图像数据紧跟在目录之后。
	dataStart := 6 + n*16
	var payload bytes.Buffer
	offset := dataStart

	for i := 0; i < n; i++ {
		size := i + 1
		dir.WriteByte(byte(16 * (i + 1) % 256))                 // Width
		dir.WriteByte(byte(16 * (i + 1) % 256))                 // Height
		dir.WriteByte(0)                                        // ColorCount
		dir.WriteByte(0)                                        // Reserved
		binary.Write(&dir, binary.LittleEndian, uint16(1))      // Planes
		binary.Write(&dir, binary.LittleEndian, uint16(32))     // BitCount
		binary.Write(&dir, binary.LittleEndian, uint32(size))   // BytesInRes
		binary.Write(&dir, binary.LittleEndian, uint32(offset)) // ImageOffset

		payload.Write(bytes.Repeat([]byte{0xAB}, size))
		offset += size
	}

	return append(dir.Bytes(), payload.Bytes()...)
}

func TestParseICO(t *testing.T) {
	raw := makeICO(t, 3)
	entries, err := parseICO(raw)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("图像数 = %d，期望 3", len(entries))
	}
	for i, e := range entries {
		if len(e.data) != i+1 {
			t.Errorf("第 %d 张数据长 %d，期望 %d", i, len(e.data), i+1)
		}
		if e.BitCount != 32 {
			t.Errorf("第 %d 张 BitCount = %d，期望 32", i, e.BitCount)
		}
	}
}

func TestParseICORejectsBadInput(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
	}{
		{"太短", []byte{1, 2}},
		{"类型不对", []byte{0, 0, 9, 0, 1, 0}},
		{"没有图像", []byte{0, 0, 1, 0, 0, 0}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := parseICO(c.raw); err == nil {
				t.Fatal("期望报错，实际通过了")
			}
		})
	}

	// 偏移越界必须被挡住：否则后面切片会直接 panic。
	t.Run("偏移越界", func(t *testing.T) {
		raw := makeICO(t, 1)
		// 把 ImageOffset 改成远超文件长度的值
		binary.LittleEndian.PutUint32(raw[6+12:], 0xFFFF)
		if _, err := parseICO(raw); err == nil {
			t.Fatal("越界偏移应当被拒绝")
		}
	})
}

// rsrcView 解析生成的 .rsrc 节，供测试断言用。
type rsrcView struct {
	data []byte
}

// leaf 描述资源树里的一个叶子。
type leaf struct {
	typeID uint32
	nameID uint32
	lang   uint32
	offset uint32 // 节内偏移（未经链接器重定位时就是这个值）
	size   uint32
}

// leaves 遍历资源树，返回全部叶子。顺序为深度优先。
func (v rsrcView) leaves(t *testing.T) []leaf {
	t.Helper()
	var out []leaf

	entriesOf := func(off uint32) []([2]uint32) {
		if int(off)+16 > len(v.data) {
			t.Fatalf("目录偏移 %d 越界", off)
		}
		n := int(binary.LittleEndian.Uint16(v.data[off+12:])) +
			int(binary.LittleEndian.Uint16(v.data[off+14:]))
		var es [][2]uint32
		for i := 0; i < n; i++ {
			p := int(off) + 16 + i*8
			es = append(es, [2]uint32{
				binary.LittleEndian.Uint32(v.data[p:]),
				binary.LittleEndian.Uint32(v.data[p+4:]),
			})
		}
		return es
	}

	for _, te := range entriesOf(0) {
		if te[1]&0x80000000 == 0 {
			t.Fatal("第一层必须全是子目录")
		}
		for _, ne := range entriesOf(te[1] & 0x7fffffff) {
			if ne[1]&0x80000000 == 0 {
				t.Fatal("第二层必须全是子目录")
			}
			for _, le := range entriesOf(ne[1] & 0x7fffffff) {
				if le[1]&0x80000000 != 0 {
					t.Fatal("第三层必须是数据条目而非目录")
				}
				p := le[1]
				out = append(out, leaf{
					typeID: te[0],
					nameID: ne[0],
					lang:   le[0],
					offset: binary.LittleEndian.Uint32(v.data[p:]),
					size:   binary.LittleEndian.Uint32(v.data[p+4:]),
				})
			}
		}
	}
	return out
}

func TestResourceTreeLayout(t *testing.T) {
	entries, err := parseICO(makeICO(t, 4))
	if err != nil {
		t.Fatal(err)
	}

	root := buildTree(entries, 3)
	size := layout(root)
	rsrc, relocs := writeRsrc(root, size)

	if len(rsrc) != size {
		t.Fatalf("节长度 = %d，layout 算出的是 %d", len(rsrc), size)
	}

	v := rsrcView{data: rsrc}
	ls := v.leaves(t)

	// 4 张图 → 4 个 RT_ICON + 1 个 RT_GROUP_ICON
	if len(ls) != 5 {
		t.Fatalf("叶子数 = %d，期望 5", len(ls))
	}

	// 每个叶子必须有一条重定位记录 —— 少一条，链接后那个资源的
	// OffsetToData 还是节内偏移而非 RVA，Windows 会读到错误的位置。
	if len(relocs) != len(ls) {
		t.Fatalf("重定位记录 %d 条，叶子 %d 个，必须一一对应", len(relocs), len(ls))
	}

	var icons, groups []leaf
	for _, l := range ls {
		switch l.typeID {
		case rtIcon:
			icons = append(icons, l)
		case rtGroupIcon:
			groups = append(groups, l)
		default:
			t.Fatalf("出现了意料之外的资源类型 %d", l.typeID)
		}

		// 所有数据必须落在节内。
		if int(l.offset)+int(l.size) > len(rsrc) {
			t.Errorf("类型 %d/ID %d 的数据越出节尾（%d+%d > %d）",
				l.typeID, l.nameID, l.offset, l.size, len(rsrc))
		}
	}

	if len(icons) != 4 {
		t.Fatalf("RT_ICON 数 = %d，期望 4", len(icons))
	}
	if len(groups) != 1 {
		t.Fatalf("RT_GROUP_ICON 数 = %d，期望 1", len(groups))
	}

	// 组资源的 ID 必须是传进去的那个。Wails 硬编码按 ID 3 加载窗口图标，
	// 对不上就会退回系统默认图标 —— 这正是任务栏白板的成因。
	if groups[0].nameID != 3 {
		t.Errorf("组资源 ID = %d，期望 3", groups[0].nameID)
	}

	// 校验每张图的数据确实被搬到了对应位置。
	for i, l := range icons {
		want := byte(0xAB)
		got := rsrc[l.offset]
		if got != want {
			t.Errorf("第 %d 张图的数据首字节 = %#x，期望 %#x", i, got, want)
		}
		if int(l.size) != i+1 {
			t.Errorf("第 %d 张图大小 = %d，期望 %d", i, l.size, i+1)
		}
	}
}

func TestGroupIconPointsAtRealIcons(t *testing.T) {
	entries, err := parseICO(makeICO(t, 3))
	if err != nil {
		t.Fatal(err)
	}
	root := buildTree(entries, 3)
	size := layout(root)
	rsrc, _ := writeRsrc(root, size)

	v := rsrcView{data: rsrc}
	ls := v.leaves(t)

	iconIDs := map[uint32]uint32{} // RT_ICON 的 ID → 数据大小
	var group leaf
	for _, l := range ls {
		if l.typeID == rtIcon {
			iconIDs[l.nameID] = l.size
		} else {
			group = l
		}
	}

	grp := rsrc[group.offset : group.offset+group.size]

	// 组目录头：reserved=0, type=1, count=图像数
	if got := binary.LittleEndian.Uint16(grp[0:]); got != 0 {
		t.Errorf("组目录 reserved = %d，期望 0", got)
	}
	if got := binary.LittleEndian.Uint16(grp[2:]); got != 1 {
		t.Errorf("组目录 type = %d，期望 1", got)
	}
	count := binary.LittleEndian.Uint16(grp[4:])
	if int(count) != len(entries) {
		t.Fatalf("组目录 count = %d，期望 %d", count, len(entries))
	}

	// 每项 14 字节，末尾 2 字节是 RT_ICON 的资源 ID。
	// 这一层对不上的话，Windows 会拿着不存在的 ID 去找图，图标就是空白。
	if want := 6 + int(count)*14; len(grp) != want {
		t.Fatalf("组目录长 %d 字节，期望 %d", len(grp), want)
	}
	for i := 0; i < int(count); i++ {
		p := 6 + i*14
		bytesInRes := binary.LittleEndian.Uint32(grp[p+8:])
		id := binary.LittleEndian.Uint16(grp[p+12:])

		size, ok := iconIDs[uint32(id)]
		if !ok {
			t.Errorf("组目录第 %d 项指向 ID %d，但没有这个 RT_ICON", i, id)
			continue
		}
		if size != bytesInRes {
			t.Errorf("组目录第 %d 项声明 %d 字节，实际资源是 %d 字节",
				i, bytesInRes, size)
		}
	}
}

func TestCOFFHeader(t *testing.T) {
	entries, err := parseICO(makeICO(t, 2))
	if err != nil {
		t.Fatal(err)
	}
	root := buildTree(entries, 3)
	size := layout(root)
	rsrc, relocs := writeRsrc(root, size)
	obj := writeCOFF(machineAMD64, relAMD64Addr32NB, rsrc, relocs)

	le := binary.LittleEndian

	if got := le.Uint16(obj[0:]); got != machineAMD64 {
		t.Errorf("machine = %#x，期望 %#x", got, machineAMD64)
	}
	if got := le.Uint16(obj[2:]); got != 1 {
		t.Errorf("节数 = %d，期望 1", got)
	}
	if got := le.Uint32(obj[12:]); got != 1 {
		t.Errorf("符号数 = %d，期望 1", got)
	}

	// 节头从第 20 字节开始。
	name := string(bytes.TrimRight(obj[20:28], "\x00"))
	if name != ".rsrc" {
		t.Errorf("节名 = %q，期望 .rsrc", name)
	}

	sizeOfRawData := le.Uint32(obj[36:])
	if int(sizeOfRawData) != len(rsrc) {
		t.Errorf("SizeOfRawData = %d，期望 %d", sizeOfRawData, len(rsrc))
	}

	ptrToRaw := le.Uint32(obj[40:])
	if int(ptrToRaw)+len(rsrc) > len(obj) {
		t.Fatalf("节数据指针 %d + %d 超出文件长 %d", ptrToRaw, len(rsrc), len(obj))
	}
	if !bytes.Equal(obj[ptrToRaw:int(ptrToRaw)+len(rsrc)], rsrc) {
		t.Error("节数据与生成的 .rsrc 内容不一致")
	}

	nRelocs := le.Uint16(obj[52:])
	if int(nRelocs) != len(relocs) {
		t.Errorf("重定位数 = %d，期望 %d", nRelocs, len(relocs))
	}

	// 每条重定位都必须指向 0 号符号（就是那个 .rsrc 节符号），
	// 且类型是 ADDR32NB —— 用错类型链接器会算出错误的地址。
	ptrToReloc := le.Uint32(obj[44:])
	for i := 0; i < int(nRelocs); i++ {
		p := int(ptrToReloc) + i*10
		if sym := le.Uint32(obj[p+4:]); sym != 0 {
			t.Errorf("第 %d 条重定位的符号索引 = %d，期望 0", i, sym)
		}
		if typ := le.Uint16(obj[p+8:]); typ != relAMD64Addr32NB {
			t.Errorf("第 %d 条重定位类型 = %#x，期望 %#x", i, typ, relAMD64Addr32NB)
		}
		// 重定位指向的位置必须在节内。
		if off := le.Uint32(obj[p:]); int(off)+4 > len(rsrc) {
			t.Errorf("第 %d 条重定位偏移 %d 超出节长 %d", i, off, len(rsrc))
		}
	}
}

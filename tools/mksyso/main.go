// mksyso 把 .ico 文件转成 Windows 资源对象文件（.syso），
// 让 go build 出来的 exe 带上图标。
//
// 为什么要自己写：exe 的图标不是靠代码里 embed 一张图就有的，它必须以
// PE 资源节的形式存在。wails3 build 会生成这个文件，但本项目用的是手写的
// go build（daemon 需要 console 子系统、GUI 需要 windowsgui，两者构建参数
// 不同），绕开了 wails 的构建流程，图标也就一起丢了。
//
// 用法（改了图标之后跑一次，产物提交进仓库）：
//
//	go run ./tools/mksyso -ico gui/build/windows/icon.ico \
//	    -out gui/rsrc_windows_amd64.syso \
//	    -out cmd/cnetworkd/rsrc_windows_amd64.syso
//
// 文件名里的 _windows_amd64 后缀是 Go 工具链的约定：只有 GOOS=windows
// GOARCH=amd64 时才会链接它，Linux 构建完全不受影响，不需要任何构建标签。
//
// 产物提交进仓库的理由：Windows 上直接 go build 就能拿到图标，
// 不必先装 Python 跑 make-icon.py，也不必多一个构建步骤。
package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"os"
	"sort"
)

// Windows 资源类型常量。只用得上这两个。
const (
	rtIcon      = 3
	rtGroupIcon = 14
)

// COFF 相关常量。
const (
	machineAMD64 = 0x8664
	machineARM64 = 0xaa64
	machine386   = 0x014c

	// .rsrc 节的属性：已初始化数据 + 可读 + 4 字节对齐。
	scnCntInitializedData = 0x00000040
	scnMemRead            = 0x40000000
	scnAlign4Bytes        = 0x00300000

	// 重定位类型：32 位「相对映像基址」地址（RVA）。
	// 资源数据条目里的 OffsetToData 是 RVA，链接时才知道 .rsrc 落在哪，
	// 所以每一处都得留一条重定位记录让链接器回填。
	relAMD64Addr32NB = 0x0003
	relARM64Addr32NB = 0x0002
	rel386Dir32NB    = 0x0007

	symClassStatic = 3
)

// icoEntry 是 .ico 文件目录里的一项，对应其中一张图。
type icoEntry struct {
	Width      byte
	Height     byte
	ColorCount byte
	Reserved   byte
	Planes     uint16
	BitCount   uint16
	BytesInRes uint32
	ImageOffet uint32

	data []byte // 该尺寸的实际图像数据
}

// parseICO 读取 .ico 文件，拆出其中每一张图。
//
// .ico 的结构是「6 字节头 + N 个 16 字节目录项 + N 段图像数据」。
// 图像数据本身可能是 BMP 也可能是 PNG（256x256 通常是 PNG），
// 这里不关心格式，原样搬进资源即可 —— Windows 两种都认。
//
// 返回的顺序保持文件内顺序。文件损坏或偏移越界时返回错误。
func parseICO(raw []byte) ([]icoEntry, error) {
	if len(raw) < 6 {
		return nil, fmt.Errorf("文件太小，不是有效的 .ico")
	}
	r := bytes.NewReader(raw)

	var hdr struct {
		Reserved uint16
		Type     uint16
		Count    uint16
	}
	if err := binary.Read(r, binary.LittleEndian, &hdr); err != nil {
		return nil, err
	}
	if hdr.Reserved != 0 || hdr.Type != 1 {
		return nil, fmt.Errorf("不是图标文件（reserved=%d type=%d）", hdr.Reserved, hdr.Type)
	}
	if hdr.Count == 0 {
		return nil, fmt.Errorf("图标文件里没有任何图像")
	}

	// 目录项在文件里是固定 16 字节的定长结构，直接按二进制布局读进来。
	// 单独定义一个结构体而不是复用 icoEntry，是因为后者多了个 data 切片字段，
	// binary.Read 处理不了。
	type dirEntry struct {
		Width      byte
		Height     byte
		ColorCount byte
		Reserved   byte
		Planes     uint16
		BitCount   uint16
		BytesInRes uint32
		ImageOffet uint32
	}

	entries := make([]icoEntry, 0, hdr.Count)
	for i := 0; i < int(hdr.Count); i++ {
		var de dirEntry
		if err := binary.Read(r, binary.LittleEndian, &de); err != nil {
			return nil, fmt.Errorf("读取第 %d 个目录项失败: %w", i, err)
		}

		end := int(de.ImageOffet) + int(de.BytesInRes)
		if int(de.ImageOffet) > len(raw) || end > len(raw) {
			return nil, fmt.Errorf("第 %d 个图像的偏移越界（%d..%d，文件长 %d）",
				i, de.ImageOffet, end, len(raw))
		}

		entries = append(entries, icoEntry{
			Width:      de.Width,
			Height:     de.Height,
			ColorCount: de.ColorCount,
			Reserved:   de.Reserved,
			Planes:     de.Planes,
			BitCount:   de.BitCount,
			BytesInRes: de.BytesInRes,
			ImageOffet: de.ImageOffet,
			data:       raw[de.ImageOffet:end],
		})
	}
	return entries, nil
}

// resNode 是资源树里的一个节点。
//
// Windows 的资源树固定三层：类型 → 名称/ID → 语言，第三层的叶子指向实际数据。
// 这里用同一个结构表示中间节点和叶子：data 非 nil 就是叶子。
type resNode struct {
	id       uint32
	children []*resNode
	data     []byte

	// 布局阶段填充
	dirOffset   int // 本节点的目录结构在 .rsrc 里的偏移
	entryOffset int // 叶子：IMAGE_RESOURCE_DATA_ENTRY 的偏移
	dataOffset  int // 叶子：实际数据的偏移
}

// buildTree 按图标资源的惯例组织出完整的资源树。
//
// 布局：
//   - RT_ICON(3)       下面每张图一个 ID（1、2、3…），各自再挂一个语言节点
//   - RT_GROUP_ICON(14) 下面只有 groupID 一项，内容是「组目录」，告诉 Windows
//     有哪些尺寸、各自对应哪个 RT_ICON 的 ID
//
// groupID 为什么重要：资源管理器显示 exe 图标时取 ID 最小的 group icon，
// 只有一个组时随便什么 ID 都行；但**程序自己**要加载图标就得知道确切的 ID。
// Wails 在 webview_window_windows.go 里硬编码了 3：
//
//	// App icon ID is 3
//	icon, err := NewIconFromResource(w32.GetModuleHandle(""), uint16(3))
//
// 对不上时它拿不到图标，窗口会退回系统默认的 IDI_APPLICATION ——
// 表现为托盘图标正常（那是另一条代码路径，直接吃 PNG）但任务栏和
// 标题栏是白板。所以默认值取 3，与 wails3 build 生成的资源保持一致。
//
// 注意 RT_ICON 与 RT_GROUP_ICON 的 ID 命名空间是各自独立的，
// 组用 3 不会和第三张图的 RT_ICON ID=3 冲突。
func buildTree(entries []icoEntry, groupID uint32) *resNode {
	const lang = 0x0409 // en-US。图标没有文字，语言其实无所谓，给个合法值。

	root := &resNode{}
	iconType := &resNode{id: rtIcon}
	groupType := &resNode{id: rtGroupIcon}

	// 每张图作为一个独立的 RT_ICON 资源，ID 从 1 开始递增。
	for i, e := range entries {
		iconID := uint32(i + 1)
		iconType.children = append(iconType.children, &resNode{
			id:       iconID,
			children: []*resNode{{id: lang, data: e.data}},
		})
	}

	// 组目录：头部与 .ico 相同，但每项末尾是 2 字节的资源 ID，
	// 而不是 .ico 里 4 字节的文件偏移。这是两者唯一的结构差异。
	var grp bytes.Buffer
	binary.Write(&grp, binary.LittleEndian, uint16(0))            // reserved
	binary.Write(&grp, binary.LittleEndian, uint16(1))            // type = icon
	binary.Write(&grp, binary.LittleEndian, uint16(len(entries))) // count
	for i, e := range entries {
		grp.WriteByte(e.Width)
		grp.WriteByte(e.Height)
		grp.WriteByte(e.ColorCount)
		grp.WriteByte(e.Reserved)
		binary.Write(&grp, binary.LittleEndian, e.Planes)
		binary.Write(&grp, binary.LittleEndian, e.BitCount)
		binary.Write(&grp, binary.LittleEndian, e.BytesInRes)
		binary.Write(&grp, binary.LittleEndian, uint16(i+1)) // 对应的 RT_ICON ID
	}

	groupType.children = append(groupType.children, &resNode{
		id:       groupID,
		children: []*resNode{{id: lang, data: grp.Bytes()}},
	})

	// 同一层内必须按 ID 升序排列，Windows 的资源查找依赖这个顺序做二分。
	root.children = []*resNode{iconType, groupType}
	for _, n := range root.children {
		sort.Slice(n.children, func(i, j int) bool {
			return n.children[i].id < n.children[j].id
		})
	}
	sort.Slice(root.children, func(i, j int) bool {
		return root.children[i].id < root.children[j].id
	})
	return root
}

const (
	sizeOfResourceDir      = 16
	sizeOfResourceDirEntry = 8
	sizeOfResourceDataEntr = 16
)

// layout 计算树里每个节点在 .rsrc 节内的偏移。
//
// 顺序：先所有目录（按层广度优先），再所有数据条目，最后所有实际数据。
// 返回 .rsrc 节的总长度。
func layout(root *resNode) int {
	off := 0

	// 第一遍：逐层排布目录结构。
	level := []*resNode{root}
	for len(level) > 0 {
		var next []*resNode
		for _, n := range level {
			n.dirOffset = off
			off += sizeOfResourceDir + len(n.children)*sizeOfResourceDirEntry
			for _, c := range n.children {
				if c.data == nil {
					next = append(next, c)
				}
			}
		}
		level = next
	}

	// 第二遍：所有叶子的 IMAGE_RESOURCE_DATA_ENTRY 排在目录之后。
	leaves := collectLeaves(root)
	for _, l := range leaves {
		l.entryOffset = off
		off += sizeOfResourceDataEntr
	}

	// 第三遍：实际数据。按 8 字节对齐 —— 图标数据里有 BMP/PNG 头，
	// 对齐能避免某些解析器在未对齐访问上出问题，代价只有几个字节。
	for _, l := range leaves {
		off = align(off, 8)
		l.dataOffset = off
		off += len(l.data)
	}
	return off
}

// collectLeaves 按树的遍历顺序收集所有叶子节点。
func collectLeaves(n *resNode) []*resNode {
	if n.data != nil {
		return []*resNode{n}
	}
	var out []*resNode
	for _, c := range n.children {
		out = append(out, collectLeaves(c)...)
	}
	return out
}

func align(v, a int) int {
	if r := v % a; r != 0 {
		return v + a - r
	}
	return v
}

// writeRsrc 生成 .rsrc 节的原始内容，并返回需要重定位的偏移列表。
//
// 需要重定位的只有一处：每个 IMAGE_RESOURCE_DATA_ENTRY 的 OffsetToData 字段。
// 它存的是 RVA（相对映像基址），而链接前 .rsrc 会落在哪个 RVA 是未知的，
// 所以先填上节内偏移，再交给链接器加上节的基址。
func writeRsrc(root *resNode, size int) ([]byte, []int) {
	buf := make([]byte, size)
	le := binary.LittleEndian

	// 写目录结构。
	var walk func(n *resNode)
	walk = func(n *resNode) {
		p := n.dirOffset
		// IMAGE_RESOURCE_DIRECTORY：前 12 字节（特征、时间戳、版本）全留 0。
		// 命名条目数恒为 0 —— 图标资源一律用数字 ID，不用字符串名。
		le.PutUint16(buf[p+12:], 0)
		le.PutUint16(buf[p+14:], uint16(len(n.children)))

		e := p + sizeOfResourceDir
		for _, c := range n.children {
			le.PutUint32(buf[e:], c.id)
			if c.data != nil {
				// 叶子：指向数据条目，高位为 0。
				le.PutUint32(buf[e+4:], uint32(c.entryOffset))
			} else {
				// 子目录：高位置 1 是「这是目录不是数据」的标志。
				le.PutUint32(buf[e+4:], uint32(c.dirOffset)|0x80000000)
			}
			e += sizeOfResourceDirEntry
		}
		for _, c := range n.children {
			if c.data == nil {
				walk(c)
			}
		}
	}
	walk(root)

	// 写数据条目与实际数据，同时记下要重定位的位置。
	var relocs []int
	for _, l := range collectLeaves(root) {
		p := l.entryOffset
		le.PutUint32(buf[p:], uint32(l.dataOffset)) // 链接器会把节的 RVA 加到这里
		le.PutUint32(buf[p+4:], uint32(len(l.data)))
		le.PutUint32(buf[p+8:], 0) // CodePage
		le.PutUint32(buf[p+12:], 0)
		relocs = append(relocs, p)

		copy(buf[l.dataOffset:], l.data)
	}
	return buf, relocs
}

// writeCOFF 把 .rsrc 节包成一个 COFF 对象文件。
//
// 布局：文件头 → 节头 → 节数据 → 重定位表 → 符号表 → 字符串表。
// 符号表里只有一个符号：.rsrc 节本身，所有重定位都相对它。
func writeCOFF(machine uint16, relocType uint16, rsrc []byte, relocs []int) []byte {
	const (
		sizeOfFileHeader    = 20
		sizeOfSectionHeader = 40
		sizeOfReloc         = 10
		sizeOfSymbol        = 18
	)

	dataOff := sizeOfFileHeader + sizeOfSectionHeader
	relocOff := dataOff + len(rsrc)
	symOff := relocOff + len(relocs)*sizeOfReloc

	var buf bytes.Buffer
	le := binary.LittleEndian

	// ── IMAGE_FILE_HEADER ──
	binary.Write(&buf, le, machine)
	binary.Write(&buf, le, uint16(1))      // 节数：只有 .rsrc
	binary.Write(&buf, le, uint32(0))      // 时间戳留 0，保证产物可复现
	binary.Write(&buf, le, uint32(symOff)) // 符号表偏移
	binary.Write(&buf, le, uint32(1))      // 符号数
	binary.Write(&buf, le, uint16(0))      // 可选头大小：对象文件恒为 0
	binary.Write(&buf, le, uint16(0))      // 特征

	// ── IMAGE_SECTION_HEADER ──
	name := make([]byte, 8)
	copy(name, ".rsrc")
	buf.Write(name)
	binary.Write(&buf, le, uint32(0))           // VirtualSize：对象文件里为 0
	binary.Write(&buf, le, uint32(0))           // VirtualAddress：同上
	binary.Write(&buf, le, uint32(len(rsrc)))   // SizeOfRawData
	binary.Write(&buf, le, uint32(dataOff))     // PointerToRawData
	binary.Write(&buf, le, uint32(relocOff))    // PointerToRelocations
	binary.Write(&buf, le, uint32(0))           // PointerToLinenumbers
	binary.Write(&buf, le, uint16(len(relocs))) // NumberOfRelocations
	binary.Write(&buf, le, uint16(0))           // NumberOfLinenumbers
	binary.Write(&buf, le, uint32(scnCntInitializedData|scnMemRead|scnAlign4Bytes))

	// ── 节数据 ──
	buf.Write(rsrc)

	// ── 重定位表 ──
	for _, r := range relocs {
		binary.Write(&buf, le, uint32(r)) // 节内偏移
		binary.Write(&buf, le, uint32(0)) // 符号索引：指向下面那个 .rsrc 符号
		binary.Write(&buf, le, relocType)
	}

	// ── 符号表：一个节符号 ──
	buf.Write(name)                   // 名字复用 ".rsrc"，不超过 8 字节所以直接内联
	binary.Write(&buf, le, uint32(0)) // Value
	binary.Write(&buf, le, uint16(1)) // SectionNumber：1 = 第一个节
	binary.Write(&buf, le, uint16(0)) // Type
	buf.WriteByte(symClassStatic)     // StorageClass
	buf.WriteByte(0)                  // NumberOfAuxSymbols

	// ── 字符串表 ──
	// 即使为空也必须写上这 4 字节的长度字段，否则解析器会读到文件末尾之外。
	binary.Write(&buf, le, uint32(4))

	return buf.Bytes()
}

// outputs 收集重复出现的 -out 参数。
type outputs []string

func (o *outputs) String() string { return fmt.Sprint(*o) }
func (o *outputs) Set(v string) error {
	*o = append(*o, v)
	return nil
}

func main() {
	var outs outputs
	icoPath := flag.String("ico", "", "输入的 .ico 文件路径")
	arch := flag.String("arch", "amd64", "目标架构：amd64 / arm64 / 386")
	groupID := flag.Uint("groupid", 3, "RT_GROUP_ICON 的资源 ID（Wails 硬编码要求 3）")
	flag.Var(&outs, "out", "输出的 .syso 路径，可重复指定")
	flag.Parse()

	if *icoPath == "" || len(outs) == 0 {
		fmt.Fprintln(os.Stderr, "用法: mksyso -ico <图标> -out <路径> [-out <路径>...]")
		os.Exit(2)
	}

	var machine, relocType uint16
	switch *arch {
	case "amd64":
		machine, relocType = machineAMD64, relAMD64Addr32NB
	case "arm64":
		machine, relocType = machineARM64, relARM64Addr32NB
	case "386":
		machine, relocType = machine386, rel386Dir32NB
	default:
		fmt.Fprintf(os.Stderr, "不支持的架构: %s\n", *arch)
		os.Exit(2)
	}

	raw, err := os.ReadFile(*icoPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取图标失败: %v\n", err)
		os.Exit(1)
	}
	entries, err := parseICO(raw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "解析图标失败: %v\n", err)
		os.Exit(1)
	}

	root := buildTree(entries, uint32(*groupID))
	size := layout(root)
	rsrc, relocs := writeRsrc(root, size)
	obj := writeCOFF(machine, relocType, rsrc, relocs)

	for _, out := range outs {
		if err := os.WriteFile(out, obj, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "写入 %s 失败: %v\n", out, err)
			os.Exit(1)
		}
		fmt.Printf("写入 %s（%d 字节，%d 个尺寸，组 ID=%d）\n",
			out, len(obj), len(entries), *groupID)
	}
}

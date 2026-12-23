package provider

import (
	"fmt"
	"io"
	"strings"

	"github.com/emersion/go-message"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/encoding/unicode"
)

// charsetAliases maps labels real mail uses (but the IANA index does
// not resolve, or resolves too narrowly) to x/text encodings. GB2312
// mail is decoded as GBK, its superset, because senders routinely emit
// GBK-only characters under a GB2312 label.
var charsetAliases = map[string]encoding.Encoding{
	"gbk":             simplifiedchinese.GBK,
	"x-gbk":           simplifiedchinese.GBK,
	"gb2312":          simplifiedchinese.GBK,
	"gb-2312":         simplifiedchinese.GBK,
	"gb_2312":         simplifiedchinese.GBK,
	"gb_2312-80":      simplifiedchinese.GBK,
	"iso-ir-58":       simplifiedchinese.GBK,
	"chinese":         simplifiedchinese.GBK,
	"csiso58gb231280": simplifiedchinese.GBK,
	"gb18030":         simplifiedchinese.GB18030,
	"hz-gb-2312":      simplifiedchinese.HZGB2312,
	"big5":            traditionalchinese.Big5,
	"big5-hkscs":      traditionalchinese.Big5,
	"cn-big5":         traditionalchinese.Big5,
	"x-x-big5":        traditionalchinese.Big5,
	"windows-1252":    charmap.Windows1252,
	"cp1252":          charmap.Windows1252,
	"x-cp1252":        charmap.Windows1252,
	"windows-1250":    charmap.Windows1250,
	"windows-1251":    charmap.Windows1251,
	"windows-1253":    charmap.Windows1253,
	"windows-1254":    charmap.Windows1254,
	"windows-1255":    charmap.Windows1255,
	"windows-1256":    charmap.Windows1256,
	"windows-1257":    charmap.Windows1257,
	"windows-1258":    charmap.Windows1258,
	"shift_jis":       japanese.ShiftJIS,
	"shift-jis":       japanese.ShiftJIS,
	"sjis":            japanese.ShiftJIS,
	"x-sjis":          japanese.ShiftJIS,
	"euc-jp":          japanese.EUCJP,
	"iso-2022-jp":     japanese.ISO2022JP,
	"euc-kr":          korean.EUCKR,
	"ks_c_5601":       korean.EUCKR,
	"ks_c_5601-1987":  korean.EUCKR,
	"utf-16le":        unicode.UTF16(unicode.LittleEndian, unicode.UseBOM),
	"utf-16be":        unicode.UTF16(unicode.BigEndian, unicode.UseBOM),
	"utf-16":          unicode.UTF16(unicode.LittleEndian, unicode.UseBOM),
}

// charsetReader converts a labelled charset to UTF-8. It is injected
// into go-message (body parts and header words) and into the IMAP
// client's WordDecoder (envelope subjects/names), so non-UTF-8 mail
// (GBK/GB18030/Big5/windows-1252/…) is stored and indexed as UTF-8
// instead of mojibake. Unknown labels error; callers keep the raw
// bytes rather than dropping the part.
func charsetReader(label string, input io.Reader) (io.Reader, error) {
	name := strings.ToLower(strings.TrimSpace(label))
	if enc, ok := charsetAliases[name]; ok {
		return enc.NewDecoder().Reader(input), nil
	}
	enc, err := ianaindex.MIME.Encoding(name)
	if enc == nil {
		enc, err = htmlindex.Get(name)
	}
	if enc == nil || err != nil {
		return nil, fmt.Errorf("不支持的字符集 %q", label)
	}
	return enc.NewDecoder().Reader(input), nil
}

func init() {
	// go-message consults this global for text-part bodies and
	// encoded-word headers (subjects, filenames, address names).
	message.CharsetReader = charsetReader
}

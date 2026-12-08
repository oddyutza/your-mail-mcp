package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"path"
	"sort"
	"strconv"
	"strings"
)

// OOXML documents are parsed as bounded ZIP/XML, without Office,
// macro execution, network access or unpacking paths onto the filesystem.
const officeEntryCap = 8 << 20
const officeTotalCap = 32 << 20

func officeKind(raw []byte) string {
	z, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil || len(z.File)>2048 { return "" }
	var types, word, sheet bool
	for _,f:=range z.File{
		switch f.Name{
		case "[Content_Types].xml": types=true
		case "word/document.xml":word=true
		case "xl/workbook.xml":sheet=true
		}
	}
	if !types||word==sheet{return ""}
	if word{return "docx"}
	return "xlsx"
}

type officeArchive struct{
	files map[string]*zip.File
	remaining int64
}
func openOffice(raw []byte)(*officeArchive,error){
	z,e:=zip.NewReader(bytes.NewReader(raw),int64(len(raw)))
	if e!=nil{return nil,e}
	if len(z.File)>2048{return nil,fmt.Errorf("office ZIP has too many entries")}
	a:=&officeArchive{files:map[string]*zip.File{},remaining:officeTotalCap}
	for _,f:=range z.File{
		if _,ok:=a.files[f.Name];ok{return nil,fmt.Errorf("duplicate office ZIP entry")}
		a.files[f.Name]=f
	}
	return a,nil
}
func(a *officeArchive) read(name string)([]byte,error){
	f:=a.files[name]
	if f==nil{return nil,fmt.Errorf("required office XML entry missing")}
	if f.UncompressedSize64>officeEntryCap||f.UncompressedSize64>uint64(a.remaining){return nil,fmt.Errorf("office XML expansion limit exceeded")}
	r,e:=f.Open();if e!=nil{return nil,e};defer r.Close()
	b,e:=io.ReadAll(io.LimitReader(r,min(int64(officeEntryCap),a.remaining)+1))
	if e!=nil{return nil,e}
	if len(b)>officeEntryCap||int64(len(b))>a.remaining{return nil,fmt.Errorf("office XML expansion limit exceeded")}
	a.remaining-=int64(len(b))
	return b,nil
}
func officeText(ctx context.Context, raw []byte, kind string)(string,error){
	a,e:=openOffice(raw);if e!=nil{return "",e}
	out:=&documentBuffer{max:documentPageCap}
	if kind=="docx"{
		files:=[]string{"word/document.xml"}
		var extra []string
		for n:=range a.files {
			if n=="word/footnotes.xml"||n=="word/endnotes.xml"||strings.HasPrefix(n,"word/header")&&strings.HasSuffix(n,".xml")||strings.HasPrefix(n,"word/footer")&&strings.HasSuffix(n,".xml"){extra=append(extra,n)}
		}
		sort.Strings(extra);files=append(files,extra...)
		for _,n:=range files{
			if e:=ctx.Err();e!=nil{return "",e}
			b,e:=a.read(n);if e!=nil{return "",e}
			if _,e=fmt.Fprintf(out,"\n[%s]\n",n);e!=nil{return "",e}
			d:=xml.NewDecoder(bytes.NewReader(b))
			inText:=false
			for{
				if e:=ctx.Err();e!=nil{return "",e}
				t,e:=d.Token();if e==io.EOF{break};if e!=nil{return "",e}
				switch x:=t.(type){
				case xml.StartElement:
					switch x.Name.Local{
					case "t":inText=true
					case "tab":if _,e=out.Write([]byte("\t"));e!=nil{return "",e}
					case "br":if _,e=out.Write([]byte("\n"));e!=nil{return "",e}
					}
				case xml.EndElement:
					if x.Name.Local=="t"{inText=false}
					if x.Name.Local=="p"{if _,e=out.Write([]byte("\n"));e!=nil{return "",e}}
				case xml.CharData:
					if inText{if _,e=out.Write(x);e!=nil{return "",e}}
				}
			}
		}
	}else{
		if e:=officeSpreadsheet(ctx,a,out);e!=nil{return "",e}
	}
	txt:=strings.TrimSpace(out.buf.String())
	if txt==""{txt="[No readable text extracted.]"}
	return "[Logical page 1 of 1 | "+kind+" native XML text; no macros or formulas executed]\n"+txt,nil
}
type officeRich struct{
	Text string `xml:"t"`
	Runs []struct{Text string `xml:"t"`} `xml:"r"`
}
func(r officeRich) text()string{
	var b strings.Builder;b.WriteString(r.Text)
	for _,run:=range r.Runs{b.WriteString(run.Text)}
	return b.String()
}
type officeCell struct{
	Ref string `xml:"r,attr"`
	Type string `xml:"t,attr"`
	Value string `xml:"v"`
	Formula string `xml:"f"`
	Inline officeRich `xml:"is"`
}
func officeSpreadsheet(ctx context.Context,a *officeArchive,out *documentBuffer)error{
	var shared []string
	if a.files["xl/sharedStrings.xml"]!=nil{
		b,e:=a.read("xl/sharedStrings.xml");if e!=nil{return e}
		d:=xml.NewDecoder(bytes.NewReader(b))
		for{
			if e:=ctx.Err();e!=nil{return e}
			t,e:=d.Token();if e==io.EOF{break};if e!=nil{return e}
			if x,ok:=t.(xml.StartElement);ok&&x.Name.Local=="si"{
				var r officeRich;if e=d.DecodeElement(&r,&x);e!=nil{return e}
				shared=append(shared,r.text());if len(shared)>250000{return fmt.Errorf("too many shared strings")}
			}
		}
	}
	b,e:=a.read("xl/workbook.xml");if e!=nil{return e}
	var book struct{Sheets []struct{Name string `xml:"name,attr"`;ID string `xml:"id,attr"`} `xml:"sheets>sheet"`}
	if e=xml.Unmarshal(b,&book);e!=nil{return e}
	b,e=a.read("xl/_rels/workbook.xml.rels");if e!=nil{return e}
	var rel struct{Items []struct{ID string `xml:"Id,attr"`;Target string `xml:"Target,attr"`;Type string `xml:"Type,attr"`;Mode string `xml:"TargetMode,attr"`} `xml:"Relationship"`}
	if e=xml.Unmarshal(b,&rel);e!=nil{return e}
	targets:=map[string]string{}
	for _,r:=range rel.Items{
		if r.Mode=="External"||!strings.HasSuffix(r.Type,"/worksheet"){continue}
		target:=r.Target
		if strings.HasPrefix(target,"/"){target=path.Clean(strings.TrimPrefix(target,"/"))}else{target=path.Clean(path.Join("xl",target))}
		if strings.HasPrefix(target,"xl/worksheets/")&&strings.HasSuffix(target,".xml"){targets[r.ID]=target}
	}
	if len(book.Sheets)>256{return fmt.Errorf("too many worksheets")}
	for _,sheet:=range book.Sheets{
		if e:=ctx.Err();e!=nil{return e}
		target:=targets[sheet.ID]
		if target==""{return fmt.Errorf("unsupported or missing worksheet relationship")}
		b,e:=a.read(target);if e!=nil{return e}
		if _,e=fmt.Fprintf(out,"\n[Sheet: %s]\n",sheet.Name);e!=nil{return e}
		d:=xml.NewDecoder(bytes.NewReader(b))
		for{
			if e:=ctx.Err();e!=nil{return e}
			t,e:=d.Token();if e==io.EOF{break};if e!=nil{return e}
			x,ok:=t.(xml.StartElement);if !ok||x.Name.Local!="c"{continue}
			var c officeCell;if e=d.DecodeElement(&c,&x);e!=nil{return e}
			val:=c.Value
			switch c.Type{
			case "s":
				i,e:=strconv.Atoi(val);if e!=nil||i<0||i>=len(shared){return fmt.Errorf("invalid shared string reference")};val=shared[i]
			case "inlineStr":val=c.Inline.text()
			}
			if c.Formula!=""{val+=" [formula: "+c.Formula+"]"}
			if val!=""{if _,e=fmt.Fprintf(out,"%s: %s\n",c.Ref,val);e!=nil{return e}}
		}
	}
	return nil
}

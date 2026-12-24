package main

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Команды обслуживания Canon (IVEC): XML по двустороннему каналу USB-принтера.
// Формат взят из драйвера Canon cnijfilter2, шаблоны сверены с canon-util (MIT, github.com/caffeaun/canon-g2730-mac-driver).

type ivecLink interface {
	Write([]byte) error
	Read(wait time.Duration) ([]byte, error) // пусто, если принтер молчит
	Close()
}

// openIVEC задаётся на Mac (ivec_darwin.go).
var openIVEC func() (ivecLink, error)
var ivecMu sync.Mutex

const (
	xmlHead = `<?xml version="1.0" encoding="utf-8" ?>`
	nsIvec  = `xmlns:ivec="http://www.canon.com/ns/cmd/2008/07/common/"`
	nsVcn   = ` xmlns:vcn="http://www.canon.com/ns/cmd/2008/07/canon/"`
	jobTag  = `<ivec:jobID>00000002</ivec:jobID>`
)

func ivecCmd(op, service, params string, vcn bool) string {
	ns := nsIvec
	if vcn {
		ns += nsVcn
	}
	return xmlHead + `<cmd ` + ns + `><ivec:contents><ivec:operation>` + op + `</ivec:operation><ivec:param_set servicetype="` + service + `">` + params + `</ivec:param_set></ivec:contents></cmd>`
}

// maintJob собирает задание обслуживания из четырёх команд.
func maintJob(op, params string, now time.Time) [][2]string {
	return [][2]string{
		{"StartJob", ivecCmd("StartJob", "maintenance", jobTag+`<ivec:bidi>1</ivec:bidi><ivec:jobname/><ivec:username/><ivec:computername/><ivec:job_description><![CDATA[ts3340]]></ivec:job_description><vcn:host_environment>mac</vcn:host_environment>`, true)},
		{"SetJobConfiguration", ivecCmd("SetJobConfiguration", "maintenance", jobTag+`<ivec:datetime>`+now.Format("20060102150405")+`</ivec:datetime>`, true)},
		{op, ivecCmd(op, "maintenance", params+jobTag, false)},
		{"EndJob", ivecCmd("EndJob", "maintenance", jobTag, false)},
	}
}

func tag(xml, name string) string {
	m := regexp.MustCompile(`(?s)<` + name + `(?:\s[^>]*)?>(.*?)</` + name + `>`).FindStringSubmatch(xml)
	if m == nil {
		return ""
	}
	s := strings.TrimSpace(m[1])
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(s, "<![CDATA["), "]]>"))
}

type Live struct {
	Status string    `json:"status"`
	Detail string    `json:"detail"`
	Code   string    `json:"code"`  // код Canon, например 1688
	Panel  string    `json:"panel"` // что горит на экране принтера, например E16
	Text   string    `json:"text"`
	Inks   []LiveInk `json:"inks"`
	Trace  string    `json:"-"`
	Worked int       `json:"worked"` // сколько секунд длилась операция
	Waste  int       `json:"waste"`  // заполнение поглотителя, -1 если неизвестно
}
type LiveInk struct {
	Model string `json:"model"`
	Icon  string `json:"icon"`
	Level int    `json:"level"`
}

// Коды из руководства TS3300.
var codes = map[string][2]string{
	"1000": {"E02", "Нет бумаги. Положите лист в задний лоток и нажмите «Чёрный» или «Цветной» на принтере"},
	"1200": {"E03", "Открыта крышка. Закройте её"}, "1203": {"E03", "Открыта крышка. Закройте её"},
	"1300": {"E03", "Застряла бумага. Вытащите лист и закройте крышку"},
	"168A": {"E04", "Картридж не установлен. Выньте оба и вставьте до щелчка"},
	"1401": {"E05", "Картридж не распознан"}, "1403": {"E05", "Картридж не распознан"}, "1430": {"E05", "Картридж не распознан"}, "1485": {"E05", "Картридж не распознан"},
	"1684": {"E14", "Картридж не распознан"}, "1682": {"E15", "Картридж не распознан"},
	"1700": {"E08", "Поглотитель чернил почти заполнен"}, "1701": {"E08", "Поглотитель чернил почти заполнен"},
	"1686": {"E13", "Принтер считает, что чернила заканчиваются"}, "1688": {"E16", "Принтер считает, что чернила закончились"},
}

var inkBlock = regexp.MustCompile(`(?s)<ivec:ink>.*?</ivec:ink>`)

func parseLive(x string) Live {
	l := Live{Status: tag(x, "ivec:status"), Detail: tag(x, "ivec:status_detail"), Code: strings.ToUpper(tag(x, "ivec:current_support_code")), Inks: []LiveInk{}, Waste: -1}
	if c, ok := codes[l.Code]; ok {
		l.Panel, l.Text = c[0], c[1]
	} else if l.Code != "" {
		l.Text = "Код Canon " + l.Code
	}
	for _, b := range inkBlock.FindAllString(x, -1) {
		n, err := strconv.Atoi(tag(b, "ivec:level"))
		if err != nil {
			n = -2
		}
		l.Inks = append(l.Inks, LiveInk{tag(b, "ivec:model"), tag(b, "ivec:icon"), n})
	}
	if w := tag(x, "ivec:wasteink"); w != "" {
		if n, err := strconv.Atoi(tag(w, "ivec:level")); err == nil {
			l.Waste = n
		}
	}
	return l
}

// ask отправляет документ и ждёт ответ именно на него: между делом принтер присылает и текущее состояние.
var serviceRe = regexp.MustCompile(`servicetype="[a-z]+"`)

var askWait = 25 * time.Second

func ask(l ivecLink, op, doc string) (string, error) { return askFor(l, op, doc, askWait) }

func askFor(l ivecLink, op, doc string, wait time.Duration) (string, error) {
	if err := l.Write([]byte(doc)); err != nil {
		for range 5 { // принтер не принимает команды, пока не вычитаны старые ответы
			if b, _ := l.Read(500 * time.Millisecond); len(b) == 0 {
				break
			}
		}
		if err = l.Write([]byte(doc)); err != nil {
			return "", err
		}
	}
	buf, want := "", ""
	if m := serviceRe.FindString(doc); op == "GetStatus" || op == "GetCapability" || op == "GetConfiguration" {
		want = m
	}
	for end := time.Now().Add(wait); time.Now().Before(end); time.Sleep(150 * time.Millisecond) {
		b, err := l.Read(time.Second)
		if err != nil {
			return "", err
		}
		buf += strings.ReplaceAll(string(b), "\x00", "")
		for {
			i := strings.Index(buf, "</cmd>")
			if i < 0 {
				break
			}
			one := buf[:i+6]
			buf = buf[i+6:]
			if tag(one, "ivec:operation") == op+"Response" && (want == "" || !strings.Contains(one, "servicetype=") || strings.Contains(one, want)) {
				return one, nil
			}
		}
	}
	return "", errors.New("Принтер не ответил на команду " + op)
}

func withIVEC(f func(ivecLink) error) error {
	if openIVEC == nil {
		return errors.New("Обслуживание работает только при подключении по USB")
	}
	ivecMu.Lock()
	defer ivecMu.Unlock()
	l, err := openIVEC()
	if err != nil {
		return err
	}
	defer l.Close()
	return f(l)
}

func liveOn(l ivecLink) (Live, string, error) {
	x, err := ask(l, "GetStatus", ivecCmd("GetStatus", "print", "", false))
	if err != nil {
		return Live{}, "", err
	}
	return parseLive(x), x, nil
}

func liveStatus() (out Live, raw string, err error) {
	err = withIVEC(func(l ivecLink) (e error) { out, raw, e = liveOn(l); return })
	return
}

// maintain выполняет обслуживание и ждёт, пока принтер снова освободится.
// Сколько ждать конца операции и с какой длительности считать, что она действительно шла.
var maintWait, maintMin = 5 * time.Minute, 4 * time.Second

// maintain выполняет обслуживание. Принтер отвечает на EndJob, только когда закончит саму операцию:
// обычная прочистка TS3340 держит ответ около 12 секунд, глубокая дольше. По IPP её не видно.
func maintain(op, params string) (last Live, err error) {
	begin, trace := time.Now(), []string{}
	defer func() {
		last.Trace = strings.Join(trace, "\n")
		if err != nil && len(trace) > 0 {
			err = errors.New(err.Error() + "\n\n" + last.Trace)
		}
	}()
	err = withIVEC(func(l ivecLink) error {
		s, _, err := liveOn(l)
		if err != nil {
			return err
		}
		last = s
		if s.Code != "" && s.Panel != "E08" {
			return fmt.Errorf("Сначала снимите ошибку %s: %s", s.Panel, s.Text)
		}
		if s.Status != "idle" {
			return errors.New("Принтер сейчас занят. Дождитесь, пока он закончит")
		}
		job := maintJob(op, params, time.Now())
		var sent time.Time
		for i, d := range job {
			wait := askWait
			if i == len(job)-1 {
				wait = maintWait
			}
			x, err := askFor(l, d[0], d[1], wait)
			trace = append(trace, fmt.Sprintf("%5.1f с  %s: %s %v", time.Since(begin).Seconds(), d[0], tag(x, "ivec:response"), err))
			if d[0] == op {
				sent = time.Now()
				if err != nil {
					continue // команда ушла, конец увидим по ответу на EndJob
				}
			}
			if err != nil {
				if sent.IsZero() {
					l.Write([]byte(job[len(job)-1][1])) // не оставляем задание открытым
					return errors.New("Принтер не ответил, операция не началась. Повторите через минуту")
				}
				return errors.New("Принтер не подтвердил, что закончил. Посмотрите на его экран")
			}
			if r := tag(x, "ivec:response"); r != "OK" {
				return fmt.Errorf("Принтер отклонил команду %s: %s %s", d[0], r, tag(x, "ivec:response_detail"))
			}
		}
		took := time.Since(sent)
		if s, _, e := liveOn(l); e == nil {
			last = s
		}
		if last.Code != "" && last.Panel != "E08" {
			return errors.New(last.Text)
		}
		if took < maintMin {
			return errors.New("Принтер принял команду, но ответил сразу, без работы. Запустите операцию кнопками на принтере")
		}
		last.Worked = int(took.Seconds())
		return nil
	})
	return
}

func cleanParams(kind, group string) (string, error) {
	g := map[string]string{"all": "all", "black": "group1", "color": "group2"}[group]
	if g == "" || kind != "regular" && kind != "deep" {
		return "", errors.New("Неизвестный вид прочистки")
	}
	return `<ivec:inkgroup>` + g + `</ivec:inkgroup><ivec:type>` + kind + `</ivec:type>`, nil
}

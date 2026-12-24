package main

import (
	"strings"
	"testing"
	"time"
)

type fakeLink struct {
	work  time.Duration // сколько держит ответ на EndJob
	hold  time.Time
	mute  string // на эту команду принтер молчит
	out   []string
	sent  []string
	busy  int
	code  string
	extra bool
}

func (f *fakeLink) Close() {}
func (f *fakeLink) Write(b []byte) error {
	op := tag(string(b), "ivec:operation")
	f.sent = append(f.sent, op)
	st := "idle"
	if op == "GetStatus" && f.busy > 0 {
		f.busy--
		st = "processing"
	}
	if op == "EndJob" && f.work > 0 {
		f.hold = time.Now().Add(f.work)
	}
	if op == f.mute {
		return nil
	}
	if f.extra {
		f.out = append(f.out, `<cmd><ivec:operation>OtherResponse</ivec:operation></cmd>`)
	}
	f.out = append(f.out, `<?xml?><cmd><ivec:contents><ivec:operation>`+op+`Response</ivec:operation><ivec:param_set servicetype="print"><ivec:response>OK</ivec:response><ivec:status>`+st+`</ivec:status><ivec:status_detail/><ivec:current_support_code>`+f.code+`</ivec:current_support_code><ivec:marker_info><ivec:ink><ivec:model>CL-446</ivec:model><ivec:icon>none</ivec:icon><ivec:level>10</ivec:level></ivec:ink><ivec:ink><ivec:model>PG-445</ivec:model><ivec:level>-2</ivec:level></ivec:ink></ivec:marker_info><ivec:wasteink><ivec:item><ivec:level>30</ivec:level></ivec:item></ivec:wasteink></ivec:param_set></ivec:contents></cmd>`)
	return nil
}
func (f *fakeLink) Read(time.Duration) ([]byte, error) {
	if len(f.out) == 0 || time.Now().Before(f.hold) {
		return nil, nil
	}
	s := f.out[0]
	f.out = f.out[1:]
	return []byte(s), nil
}

func TestMaintain(t *testing.T) {
	askWait, maintWait, maintMin = 300*time.Millisecond, time.Second, 100*time.Millisecond
	p, _ := cleanParams("regular", "black")
	for _, c := range []struct {
		name string
		f    *fakeLink
		want string
	}{
		{"работает", &fakeLink{extra: true, work: 250 * time.Millisecond}, ""},
		{"ответил сразу", &fakeLink{}, "без работы"},
		{"молчит на команду", &fakeLink{mute: "Cleaning"}, ""},
		{"не подтвердил конец", &fakeLink{mute: "EndJob"}, "не подтвердил"},
		{"не начал", &fakeLink{mute: "StartJob"}, "не началась"},
		{"ошибка чернил", &fakeLink{code: "1688"}, "E16"},
	} {
		openIVEC = func() (ivecLink, error) { return c.f, nil }
		if c.name == "молчит на команду" {
			c.f.work = 250 * time.Millisecond
		}
		l, err := maintain("Cleaning", p)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Fatal(c.name, err)
		}
		if c.name == "работает" && (l.Waste != 30 || len(l.Inks) != 2 || l.Inks[1].Level != -2) {
			t.Fatalf("%+v", l)
		}
		if c.name == "не начал" && c.f.sent[len(c.f.sent)-1] != "EndJob" {
			t.Fatal("задание осталось открытым", c.f.sent)
		}
	}
}

func TestCleaningTemplate(t *testing.T) {
	p, _ := cleanParams("regular", "all")
	want := `<cmd xmlns:ivec="http://www.canon.com/ns/cmd/2008/07/common/"><ivec:contents><ivec:operation>Cleaning</ivec:operation><ivec:param_set servicetype="maintenance"><ivec:inkgroup>all</ivec:inkgroup><ivec:type>regular</ivec:type><ivec:jobID>00000002</ivec:jobID></ivec:param_set></ivec:contents></cmd>`
	if got := maintJob("Cleaning", p, time.Now())[2][1]; !strings.HasSuffix(got, want) {
		t.Fatal(got)
	}
}

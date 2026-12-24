"""Заглушка Canon TS3300: IPP Get-Printer-Attributes + eSCL. Для проверки без принтера."""
import http.server, struct, io, sys, json, re, time
from PIL import Image, ImageDraw
ST={'markers':[('Black','#000000',0),('Color','#00FFFF#FF00FF#FFFF00',62)],'reasons':['marker-supply-empty-error'],'state':5,'busy':0}
if len(sys.argv)>2: ST.update(json.loads(sys.argv[2]))
def ipp(rid):
    o=b'\x02\x00\x00\x00'+rid
    def a(t,n,vs):
        r=b''
        for i,v in enumerate(vs):
            nn=n.encode() if i==0 else b''
            v=v if isinstance(v,bytes) else v.encode()
            r+=bytes([t])+struct.pack('>H',len(nn))+nn+struct.pack('>H',len(v))+v
        return r
    I=lambda x:struct.pack('>i',x)
    o+=b'\x01'+a(0x47,'attributes-charset',['utf-8'])+a(0x48,'attributes-natural-language',['en'])+b'\x04'
    o+=a(0x41,'printer-make-and-model',['Canon TS3300 series'])+a(0x23,'printer-state',[I(ST['state'])])+a(0x44,'printer-state-reasons',ST['reasons'] or ['none'])
    m=ST['markers']
    if m: o+=a(0x42,'marker-names',[x[0] for x in m])+a(0x42,'marker-colors',[x[1] for x in m])+a(0x21,'marker-levels',[I(x[2]) for x in m])
    o+=b'\x34\x00\x09media-col\x00\x00'+b'\x4a\x00\x00\x00\x01x'+b'\x21\x00\x00\x00\x04'+I(5)+b'\x37\x00\x00\x00\x00'
    return o+b'\x03'
CAPS='''<?xml version="1.0"?><scan:ScannerCapabilities xmlns:pwg="http://www.pwg.org/schemas/2010/12/sm" xmlns:scan="http://schemas.hp.com/imaging/escl/2011/05/03"><pwg:Version>2.5</pwg:Version><scan:Platen><scan:PlatenInputCaps><scan:MinWidth>16</scan:MinWidth><scan:MaxWidth>2550</scan:MaxWidth><scan:MaxHeight>3508</scan:MaxHeight><scan:SettingProfiles><scan:SettingProfile><scan:ColorModes><scan:ColorMode>RGB24</scan:ColorMode><scan:ColorMode>Grayscale8</scan:ColorMode></scan:ColorModes><scan:SupportedResolutions><scan:DiscreteResolutions>%s</scan:DiscreteResolutions></scan:SupportedResolutions></scan:SettingProfile></scan:SettingProfiles></scan:PlatenInputCaps></scan:Platen></scan:ScannerCapabilities>'''%''.join(f'<scan:DiscreteResolution><scan:XResolution>{r}</scan:XResolution><scan:YResolution>{r}</scan:YResolution></scan:DiscreteResolution>' for r in(75,150,300,600))
jobs={}
class H(http.server.BaseHTTPRequestHandler):
    protocol_version='HTTP/1.1'
    def log_message(s,*a): sys.stderr.write((a[0]%a[1:])+'\n')
    def out(s,c,b=b'',t='text/xml',h={}):
        s.send_response(c)
        for k,v in h.items(): s.send_header(k,v)
        s.send_header('Content-Type',t);s.send_header('Content-Length',str(len(b)));s.end_headers();s.wfile.write(b)
    def do_POST(s):
        b=s.rfile.read(int(s.headers.get('Content-Length',0)))
        if s.path=='/ipp/print': return s.out(200,ipp(b[4:8]),'application/ipp')
        if s.path=='/eSCL/ScanJobs':
            g=lambda n:re.search(rb'<\w+:%s>([^<]+)<'%n,b).group(1).decode()
            jobs['7']=[int(g(b'Width')),int(g(b'Height')),int(g(b'XResolution')),g(b'ColorMode'),0]
            return s.out(201,h={'Location':'http://wrong-host.local/eSCL/ScanJobs/7'})
        s.out(404)
    def do_DELETE(s): jobs.pop('7',None); s.out(200)
    def do_GET(s):
        if s.path=='/eSCL/ScannerCapabilities': return s.out(200,CAPS.encode())
        if s.path.endswith('/NextDocument'):
            j=jobs.get('7')
            if not j: return s.out(404)
            j[4]+=1
            if j[4]<3: return s.out(503)
            w,h=j[0]*j[2]//300,j[1]*j[2]//300
            im=Image.new('RGB',(w,h),'#fbfaf6');d=ImageDraw.Draw(im)
            for i in range(24): d.rectangle([w*.12,h*(.12+i*.03),w*(.85 if i%5 else .6),h*(.12+i*.03)+h*.008],fill='#555')
            d.rectangle([w*.12,h*.05,w*.5,h*.08],fill='#14352B')
            if j[3]!='RGB24': im=im.convert('L')
            o=io.BytesIO();im.save(o,'JPEG',quality=85);return s.out(200,o.getvalue(),'image/jpeg')
        s.out(404)
http.server.ThreadingHTTPServer(('127.0.0.1',int(sys.argv[1])),H).serve_forever()

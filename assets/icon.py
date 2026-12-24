from PIL import Image, ImageDraw
S=2048;im=Image.new('RGBA',(S,S),(0,0,0,0));d=ImageDraw.Draw(im)
R=lambda b,r,f:d.rounded_rectangle([x*2 for x in b],r*2,fill=f)
R((100,100,924,924),185,'#14352B')
for x,cols in((228,('#1296C4','#C42E7C','#E3BC1C')),(532,('#1B211F',))):   # два картриджа, как в принтере
    R((x,268,x+264,716),44,'#F5F6F1');R((x+52,706,x+212,756),20,'#F5F6F1')
    w=(264-48-(len(cols)-1)*10)/len(cols)
    for i,c in enumerate(cols):
        a=x+24+i*(w+10);R((a,292+(120 if len(cols)>1 else 210),a+w,692),16,c)
im=im.resize((1024,1024),Image.LANCZOS);im.save('assets/icon.png');im.save('assets/icon.icns')

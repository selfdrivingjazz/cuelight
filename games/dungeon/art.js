// Low-resolution scenic layers. Paint the masonry once per room; only the
// visitor, lamp, fireflies and water highlights move between frames.
const screen = document.querySelector("canvas");
const layer = document.createElement("canvas");
layer.width = screen.width;
layer.height = screen.height;
let ctx, seed, timer;
function random(limit) {
  seed = (Math.imul(1664525, seed) + 1013904223) >>> 0;
  return Math.floor(seed / 4294967296 * limit);
}
function box(x,y,w,h,c) {
  ctx.fillStyle = c;
  ctx.fillRect(Math.round(x),Math.round(y),w,h);
}
function oval(x,y,w,h,c) {
  for (let a=-h; a<=h; a++) {
    const r = Math.round(w*Math.sqrt(1-a*a/(h*h)));
    box(x-r,y+a,2*r+1,1,c);
  }
}
function gleam(x,y,r,c) {
  const light = ctx.createRadialGradient(x,y,0,x,y,r);
  light.addColorStop(0,c); light.addColorStop(1,"transparent");
  box(x-r,y-r,2*r,2*r,light);
}
function sprite(x,y,pixels,colors,scale=1) {
  pixels.forEach((row,j) => [...row].forEach((v,i) => {
    if (v!==".") box(x+i*scale,y+j*scale,scale,scale,colors[v]);
  }));
}
const cloak = [
  ".....rrrrr.....","....raaaarr....","...raaaaaarr...","..raaabbbbbrr..","..raaabbbbbrr..",".rraabbcbbcbr..",
  ".rrabbbbbbbbr..","..rrrddddddr...",".brrraaaarrrd..","..brrraarrrb...","..brararrrbbd..",".brrarrrrbb....",
  "brraarrrrbb....","brrrrrrbbbbb...","..bbbbb..bb....","...bbb...bbb...",
];
const palette = {r:"#c63e45",a:"#ff8153",b:"#18112a",c:"#fff4aa",d:"#ffe681"};

function architecture(art,room,floor,clear) {
  seed = floor * 83 + room.length;
  const [high,low,lit,shadow] = clear ? ["#c45256","#ffd471","#fff4b3","#813c72"]
    : room === "market" || room === "garden" ? ["#451b68","#f06d87","#ffbe94","#722774"]
    : room === "lost" || room === "warden" ? ["#2e153c","#bd375a","#feb993","#6d2050"]
    : ["#15285b","#25acb3","#99f4cd","#18577c"];
  const background = ctx.createLinearGradient(0,0,0,137);
  background.addColorStop(0,high); background.addColorStop(1,low);
  box(0,0,400,225,background);
  gleam(212,92,115,lit+"bb");
  for(let i=0;i<180;i++) box(random(400),random(110),1,1,lit+"77");
  // Distant belfries and hanging bridges fade into the light shaft.
  for(let i=0;i<36;i++) {
    const x=random(400), y=52+random(75), w=5+random(18);
    const c=shadow+"77";
    box(x,y,w,140-y,c); box(x-2,y,4+w,2,c);
    for(let j=0;j<w/2;j++) box(x+j,y-j*2,w-2*j,2,c);
    for(let j=0;j<4;j++) box(x+2+random(w-3),y+3+random(35),1,3,lit+"99");
  }
  for(const x of [69,283]) {
    for(let i=0;i<52;i++) box(x+i,80+Math.sin(i*.06)*15,1,2,shadow);
  }
  for (let i=0;i<20;i++) {
    const x=random(400);
    box(x,0,1,118,lit+"22"); box(x+1,0,random(6),125,lit+"0d");
  }
  box(0,126,400,99,high);
  for(let i=0;i<200;i++) box(random(400),126+random(25),random(14)+1,1,lit+"66");
  // Staggered stone arch. A luminous inner lip separates the layers.
  for(const side of [-1,1]) {
    const X = (d,w=0) => side<0 ? 200-d-w : 200+d;
    for(let a=0;a<=105;a++) {
      const r= Math.round(110*Math.sin(Math.min(a,90)*Math.PI/180));
      const y= Math.round(104-102*Math.cos(Math.min(a,90)*Math.PI/180));
      box(X(r,115),y,115,5,"#15152f");
      box(X(r,5),y,5,4,"#29617a");
      box(X(r+8,5),y,5,4,"#29335a");
      box(X(r+19,11),y,11,4,"#202644");
      if(a%10===0) box(X(r+4,19),y,19,2,"#12122a");
    }
    for(let j=0;j<13;j++) {
      const w=22+random(7),y=32+j*9;
      const d=Math.max(69,Math.round(Math.sqrt(Math.max(0,1-((y-100)/97)**2))*110));
      box(X(d+1,w),y,w,8,"#292b4a"); box(X(d+1,4),y,4,8,"#366181");
      box(X(d-1,2),y,2,8,lit+"aa"); box(X(d+7,8),y+1,8,1,"#3c4360");
      for(let k=0;k<7;k++) box(X(d+random(25),2),y+random(8),2,1,"#0e172d66");
    }
    for(let j=0;j<5;j++) {
      const y=97+j*4;
      box(X(102+j,38),y,38,3,"#2e3754"); box(X(102+j,9),y,9,1,lit+"99");
    }
    for(let i=0;i<67;i++) {
      const d=40+random(160),len= Math.round(random(d)*.55);
      box(X(d,1),0,1,len,"#12132e");
      for(let k=0;k<len;k+=4) {
        const shade=k+7>len?"#307472":"#153950";
        box(X(d+random(4),3),k,3,3,shade); box(X(d-random(4),2),k+2,2,3,shade);
      }
    }
    for(const d of [66,144,163]) {
      const y= d===66 ? (side===1?38:51) : 64+random(44);
      box(X(d,1),0,1,y,"#27142d");
      const x=X(d);
      box(x-4,y-1,9,2,"#542942"); box(x-3,y+1,7,10,"#d46139");
      box(x-2,y+2,5,8,"#ffd062");box(x-4,y+11,9,2,"#58314a");
      gleam(x,y+6,25,"#ff7621b3");box(x-1,y+4,3,5,"#fff9b4");
    }
    for(let j=0;j<82;j++) {
      const d=100+random(100),y=136-random(d-92);
      oval(X(d),y,random(12)+4,random(5)+2,"#11122a");
      box(X(d,9),y,9,150-y,"#11122a");
    }
  }
  // Stone causeway and mossy ledges.
  box(0,150,400,75,"#0c0b1a");
  for(let j=0;j<3;j++) for(let x=j%2?-14:0;x<400;x+=28) {
    const y=141+j*9;
    box(x,y,27,8,["#3e3653","#25213d","#16162d"][j]);
    box(x,y,27,1,j?"#3e3653":"#66a3a0");
    for(let k=0;k<4;k++)box(x+random(22),y+random(7),random(6)+1,1,"#17142a77");
  }
  for(let i=0;i<390;i++) {
    const x=random(400),h=random(15)+2;
    if(Math.abs(x-195)<97)continue;
    box(x,141-h,2,h,"#21515a");box(x,141-h,2,3,"#41a58a");
    if(i%5===0) {oval(x,140-h,2,2,"#eb6255");box(x,138-h,1,2,"#ffe08b");}
  }
  for(let i=0;i<65;i++) box(91+random(210),142+random(4),1+random(5),1,"#f1b67677");
  // Dress the stage for each encounter.
  if (art==="bell" || art==="bells") {
    for(const d of art==="bell"?[0]:[-42,0,42]) {
      const x=216+d, y=66+Math.abs(d)/4, size=d===0?1:.64;
      box(x-2,0,5,y,"#211428");
      for(let j=0;j<y;j+=6)box(x-3,j,7,3,"#945644");
      gleam(x,y+20,62,"#fff292b3");
      oval(x,y-4,6,7,"#754035"); oval(x,y-4,3,4,"#2c1a35");
      oval(x,y+38*size,6,8,"#954134");
      for(let j=0;j<39*size;j++) {
        const a=j/size, w=Math.round((a<12?Math.sqrt(156-(a-12)**2)+2:15+(a-12)**2/83)*size);
        box(x-w-1,y+j,w*2+3,1,"#482036");
        box(x-w,y+j,w*2,1,"#a74737");box(x-w,y+j,Math.round(w*1.42),1,"#e68042");
        box(x-w+1,y+j,Math.round(w*.65),1,"#ffbd58");box(x-w+3,y+j,Math.ceil(w*.17),1,"#fff398");
        if([10,12,29,31,36].includes(Math.floor(a)))box(x-w-1,y+j,w*2+3,1,a===29||a===10?"#ffe484":"#923833");
      }
      for(let j=-5;j<6;j++) box(x-5+Math.abs(j),y+20*size+j,11-Math.abs(j)*2,1,"#753034");
      box(x-1,y+20*size-2,3,5,"#ffed8a");
    }
  }
}

function visitor(art,x,y,t) {
  if (art==="ghost") {
    gleam(x,y,44,"#53f5ecaa");
    oval(x,y,22,27,"#4daac0");oval(x-2,y,20,25,"#b4f6d7");
    for(let i=0;i<5;i++)oval(x-17+i*8,y+19,4,5+Math.round(3*Math.sin(i+t)),"#b4f6d7");
    oval(x-6,y-5,16,12,"#292144");
    for(const a of [-15,-3])box(x+a,y-8,4,7,"#ffce75");
    for(let i=0;i<3;i++)box(x-11+i*10,y-34,4,12,"#ffbb55");
    box(x-11,y-26,24,4,"#ffdc77");
  } else if (art==="moth") {
    for(const side of [-1,1]) {
      const wing= Math.round(24+Math.sin(t*2)*3)*side;
      for(let k=0;k<2;k++) {
        const a=x+wing*(1-k*.23), b=y-8+k*22;
        oval(a,b,16-k*4,19-k*7,"#432044");oval(a,b,14-k*4,16-k*7,"#ec5e54");
        oval(a,b,10-k*4,11-k*5,"#ffa85d");oval(a,b,6-k*3,7-k*4,"#783168");
        oval(a-1,b-1,3,3,"#ffefd0");
      }
      for(let i=0;i<14;i++) box(x+side*(6+i),y-13-i,2,2,"#2c1732");
      oval(x+side*20,y-27,2,2,"#ffe997");
    }
    oval(x,y+9,12,20,"#502452");oval(x,y-3,15,12,"#ffc688");oval(x,y-5,13,11,"#fff2b8");
    for(const a of [-7,3]) oval(x+a,y-4,2,4,"#26122a");
    box(x-12,y+8,24,4,"#df4852");box(x-3,y+7,5,5,"#ffef92");
  } else if (art==="egg") {
    gleam(x,y,40,"#c8f7fcaa");oval(x,y,14,21,"#817bbb");oval(x-2,y-2,11,18,"#d5fff1");
    for(let j=0;j<4;j++) box(x-10+j*5,y+j%2*4,5,3,"#564b95");
  } else if (art==="flower") {
    for(const side of [-1,1]) {
      const a=x+side*23;
      box(a,y,3,44,"#225f61");
      for(let j=0;j<6;j++)oval(a+Math.sin(j*1.047)*12,y+Math.cos(j*1.047)*12,7,8,side>0?"#ffd988":"#5a326d");
      oval(a,y,9,9,"#271936");box(a-3,y-3,6,6,"#ffc168");
    }
  }
}

export function draw(art,room,floor,clear) {
  clearInterval(timer);
  ctx=layer.getContext("2d");
  architecture(art,room,floor,clear);
  ctx=screen.getContext("2d");
  const motes=Array.from({length:52},()=>[random(320)+40,random(105)+24,random(24)]);
  const paint=()=>{
    const t=performance.now()/550;
    ctx.drawImage(layer,0,0);
    visitor(art,217,94+Math.round(Math.sin(t)*3),t);
    oval(149,142,16,2,"#1c142d");
    const bob=Math.round(Math.sin(t));
    sprite(134,110+bob,cloak,palette,2);
    box(161,127+bob,2,9,"#231731");box(158,131+bob,8,8,"#a54a31");
    gleam(162,134,20,"#ff9236ca");box(160,132+bob,4,5,"#fff6a2");
    for (const [x,y,p] of motes) {
      const a=x+Math.cos(p+t*.5)*7, b=y+Math.sin(t*.7+p)*5, v=Math.sin(t+p);
      if(v>0.76)gleam(a,b,6,"#fff7a762");
      box(a,b,v>.93?2:1,1,v>.4?"#fff6a7":"#fff4ae77");
    }
  };
  paint();
  if (!matchMedia("(prefers-reduced-motion: reduce)").matches) timer=setInterval(paint,90);
}

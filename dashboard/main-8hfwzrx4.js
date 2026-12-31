import{Bn}from"./main-se3vm1ym.js";import{qr}from"./entry-main-gw3w36rp.js";import{useEffect as f,useState as s}from"react";var e=null,l=null;function qt(){let[r,t]=s(e||{supported:!1,levels:[],default:Bn});return f(()=>{if(e?.supported)return;let o=!0;return l||=qr.info().finally(()=>{l=null}),l.then((n)=>{if(e=n,o)t(n)}).catch(()=>{return}),()=>{o=!1}},[]),r}
export{qt};

//# debugId=0DC40E2A0B47C59864756E2164756E21
//# sourceMappingURL=main-8hfwzrx4.js.map

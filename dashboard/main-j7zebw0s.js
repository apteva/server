import{Dr}from"./entry-main-zefksv5d.js";import{na}from"./main-s47gm56d.js";import{useEffect as f,useState as s}from"react";var e=null,l=null;function ve(){let[r,t]=s(e||{supported:!1,levels:[],default:na});return f(()=>{if(e?.supported)return;let o=!0;return l||=Dr.info().finally(()=>{l=null}),l.then((n)=>{if(e=n,o)t(n)}).catch(()=>{return}),()=>{o=!1}},[]),r}
export{ve};

//# debugId=AB9F6620A8AA046B64756E2164756E21
//# sourceMappingURL=main-j7zebw0s.js.map

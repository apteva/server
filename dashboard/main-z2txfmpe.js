import{Hn}from"./main-r5pn8tbz.js";import{es}from"./entry-main-ky4a8j74.js";import{useEffect as f,useState as s}from"react";var e=null,l=null;function qt(){let[r,t]=s(e||{supported:!1,levels:[],default:Hn});return f(()=>{if(e?.supported)return;let o=!0;return l||=es.info().finally(()=>{l=null}),l.then((n)=>{if(e=n,o)t(n)}).catch(()=>{return}),()=>{o=!1}},[]),r}
export{qt};

//# debugId=136856728D802C9B64756E2164756E21
//# sourceMappingURL=main-z2txfmpe.js.map

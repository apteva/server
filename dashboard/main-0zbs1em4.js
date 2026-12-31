var Er={large:"",medium:"",small:""};function yt(o){let e=new Set,n=[];for(let t of o){if(e.has(t.provider_key))continue;e.add(t.provider_key),n.push(t)}return n}function Tr(o){let e=new Map;for(let n of o){let t=n.project_id||"global",r=`${n.provider_key}:${t}`,i=e.get(r)||[];i.push(n),e.set(r,i)}return[...e.entries()]}
export{Er,yt,Tr};

//# debugId=2B2259A0246EBBC664756E2164756E21
//# sourceMappingURL=main-0zbs1em4.js.map

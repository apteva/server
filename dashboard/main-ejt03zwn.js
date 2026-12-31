var Lr={large:"",medium:"",small:""};function yt(o){let e=new Set,n=[];for(let t of o){if(e.has(t.provider_key))continue;e.add(t.provider_key),n.push(t)}return n}function Mr(o){let e=new Map;for(let n of o){let t=n.project_id||"global",r=`${n.provider_key}:${t}`,i=e.get(r)||[];i.push(n),e.set(r,i)}return[...e.entries()]}
export{Lr,yt,Mr};

//# debugId=508D0361EF5573F264756E2164756E21
//# sourceMappingURL=main-ejt03zwn.js.map

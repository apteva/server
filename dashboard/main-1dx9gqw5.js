var Ir={large:"",medium:"",small:""};function ht(o){let e=new Set,n=[];for(let t of o){if(e.has(t.provider_key))continue;e.add(t.provider_key),n.push(t)}return n}function Er(o){let e=new Map;for(let n of o){let t=n.project_id||"global",r=`${n.provider_key}:${t}`,i=e.get(r)||[];i.push(n),e.set(r,i)}return[...e.entries()]}
export{Ir,ht,Er};

//# debugId=2E08A87A5F68A8E464756E2164756E21
//# sourceMappingURL=main-1dx9gqw5.js.map

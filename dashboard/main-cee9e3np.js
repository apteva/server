var os={large:"",medium:"",small:""};function At(o){let e=new Set,n=[];for(let t of o){if(e.has(t.provider_key))continue;e.add(t.provider_key),n.push(t)}return n}function is(o){let e=new Map;for(let n of o){let t=n.project_id||"global",r=`${n.provider_key}:${t}`,i=e.get(r)||[];i.push(n),e.set(r,i)}return[...e.entries()]}
export{os,At,is};

//# debugId=0C9643060C47372F64756E2164756E21
//# sourceMappingURL=main-cee9e3np.js.map

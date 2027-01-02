var fs={large:"",medium:"",small:""};function Lt(o){let e=new Set,n=[];for(let t of o){if(e.has(t.provider_key))continue;e.add(t.provider_key),n.push(t)}return n}function gs(o){let e=new Map;for(let n of o){let t=n.project_id||"global",r=`${n.provider_key}:${t}`,i=e.get(r)||[];i.push(n),e.set(r,i)}return[...e.entries()]}
export{fs,Lt,gs};

//# debugId=1E610C33AB6323E364756E2164756E21
//# sourceMappingURL=main-mdm0mxzf.js.map
